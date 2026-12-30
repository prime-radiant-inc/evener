import type { ItemModel, ProjectedEntry, ThreadModel, TranscriptProjection, TurnModel } from "@evener/appwire-client";
import { makeTranscriptDisplayConfig, scopedDisclosureId } from "@evener/appwire-client";
import { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { act, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { createRef } from "react";
import { afterEach, beforeEach, expect, test, vi } from "vitest";
import { useStore } from "zustand";
import { ClientProvider } from "../../../shell/clientContext";
import { conversationPaneLifetime } from "../../../shell/paneLifetime";
import { type OpenPaneRecord, resetWorkspaceStoreForTests, workspaceStore } from "../../../shell/workspace";
import { connectionStore, resetConnectionStoreForTests } from "../../../stores/connection";
import { activityThread, answerActivityRead } from "../../../stores/sessionActivityTestUtils";
import { resetThreadsStoreForTests } from "../../../stores/threads";
import { resetTranscriptDisplayStoreForTests, transcriptDisplayStore } from "../../../stores/transcriptDisplay";
import { installIosUserAgent } from "../../../testing/iosUserAgent";
import { makeTranscriptPreviewModel } from "../../../transcriptDisplay/previewFixture";
import type { VirtualListHandle } from "../../../widgets";
import { resetDisclosureStoreForTests, setDisclosureOpen } from "../../../widgets/disclosure/disclosureStore";
import Session from "../Session";
// Registers the tool descriptors (fsTools' read_file is fold: "quiet") the
// same way the real session pane does - through TurnBlock's side-effect
// import of ./tools.
import "./TurnBlock";
import {
  type CapturedTranscriptView,
  captureTranscriptView,
  resetTranscriptViewRegistryForTests,
  transitionTranscriptViews,
} from "./flow/transcriptViewRegistry";
import { positionForAnchor, readingPointOffset } from "./flow/viewAnchor";
import {
  TranscriptBody,
  type TranscriptBodyRow,
  transcriptAnchorEntriesForRows,
  transcriptEligibleDisclosureIdsForRows,
  transcriptRowsForProjection,
} from "./TranscriptBody";
import {
  headTurn,
  type MountReadingBodyOptions,
  mountReaderScene,
  mountReadingBody,
  noticeItem,
  readerTouch,
  readerWireTurns,
  turnWithItems,
} from "./transcriptReaderTestUtils";
import {
  holdReaderFrames,
  installTranscriptGeometry,
  type TranscriptTestGeometry,
} from "./transcriptReadingGeometryTestUtils";
import { retainedTranscriptReadView } from "./transcriptReadView";
import { resetTranscriptPagingForTests } from "./useTranscript";

const mountedReadingBodies: Awaited<ReturnType<typeof mountReadingBody>>[] = [];

/** Mounts a reading body, records it in the file's disposed-body list, and returns its handle. */
async function mountReadingBodyTracked(options: MountReadingBodyOptions) {
  const body = await mountReadingBody(options);
  mountedReadingBodies.push(body);
  return body;
}

/** Disposes every reading body the tests mounted, in mount order, then empties the list. */
afterEach(() => {
  vi.useRealTimers();
  for (const body of mountedReadingBodies.splice(0)) body.dispose();
});

beforeEach(resetDisclosureStoreForTests);

async function notifyWithNewRows(
  external: Pick<Awaited<ReturnType<typeof mountReadingBody>>, "notify" | "observedTargets">,
  frames?: ReturnType<typeof holdReaderFrames>,
) {
  const delivered = new Set<Element>();
  let pending = external.observedTargets();
  let updates = 0;
  // A range change can attach refs after this observer delivery. The browser
  // observes those new rows too, even while upstream skips ref reads mid-scroll.
  // Reconciliation frames can mount another window before its observations.
  while (pending.length > 0 || (frames?.pending.size ?? 0) > 0) {
    if (++updates > 100) throw new Error("Transcript rendering updates did not settle");
    const targets = new Set(pending);
    for (const target of targets) delivered.add(target);
    await act(async () => external.notify((target) => targets.has(target)));
    pending = external.observedTargets().filter((target) => !delivered.has(target));
  }
}

test.each(["input", "close", "reset", "replacement"] as const)(
  "real same-ref read-only readers isolate %s with pending measurements",
  async (action) => {
    resetWorkspaceStoreForTests();
    resetThreadsStoreForTests();
    resetTranscriptPagingForTests();
    const fake = new FakeClient("ready");
    fake.on("thread/read", ({ ref, includeTurns, requestGeneration }) => {
      if (!ref) throw new Error("Actual read-only hydration requires ref");
      const read = activityThread(ref);
      return {
        ...read,
        requestGeneration,
        thread: { ...read.thread, turns: includeTurns === false ? [] : readerWireTurns(ref) },
      };
    });
    fake.on("thread/unsubscribe", () => ({}));
    fake.on("evener/thread/activity/read", answerActivityRead);
    connectionStore.getState().connect(fake);
    const a: OpenPaneRecord = { id: "reader-a", type: "session", params: { ref: "shared" }, slot: "main" };
    const b: OpenPaneRecord = { id: "reader-b", type: "session", params: { ref: "shared" }, slot: "secondary" };
    workspaceStore.setState({ panes: [a, b] });
    const av = retainedTranscriptReadView(conversationPaneLifetime(a), "shared", "session");
    const bv = retainedTranscriptReadView(conversationPaneLifetime(b), "shared", "session");
    const ag = { width: 152, viewportHeight: 400, rowHeights: [1600, 1000] };
    const bg = { width: 152, viewportHeight: 400, rowHeights: [1600, 1000] };
    const external = installTranscriptGeometry((element) => (element.closest('[data-reader="reader-a"]') ? ag : bg));
    const frames = holdReaderFrames();
    function Readers() {
      const panes = useStore(workspaceStore, (state) => state.panes);
      return panes
        .filter((pane) => pane.type === "session")
        .map((pane) => {
          const view = retainedTranscriptReadView(conversationPaneLifetime(pane), "shared", "session");
          return (
            <div key={view.id} data-reader={pane.id}>
              <Session focused={false} params={{ ref: "shared" }} paneId={pane.id} />
            </div>
          );
        });
    }
    const mounted = render(
      <ClientProvider client={fake}>
        <Readers />
      </ClientProvider>,
    );
    const portFor = (id: string) => {
      const port = mounted.container.querySelector<HTMLElement>(
        `[data-reader="${id}"] [data-testid="transcript-virtual-list"] > div`,
      );
      if (!port) throw new Error("Real read-only content has no port");
      return port;
    };
    try {
      await screen.findAllByText("shared current reading content");
      await act(async () => external.notify());
      await act(async () => frames.release());
      await act(async () => frames.release());
      const ap = portFor(a.id);
      const bp = portFor(b.id);
      await act(async () => {
        fireEvent.wheel(ap, { deltaY: -100 });
        ap.scrollTop = 1000;
        fireEvent.scroll(ap);
        fireEvent.wheel(bp, { deltaY: -100 });
        bp.scrollTop = 600;
        fireEvent.scroll(bp);
      });
      await act(async () => {
        ap.scrollTop = 900;
        fireEvent.scroll(ap);
        bp.scrollTop = 500;
        fireEvent.scroll(bp);
      });
      expect([ap.scrollTop, bp.scrollTop]).toEqual([900, 500]);
      ag.width = 352;
      ag.rowHeights[0] = 700;
      await act(async () => external.notify((target) => target === ap));
      if (action === "input") {
        const neighborRevision = bv.positioningRevision;
        await act(async () => {
          fireEvent.wheel(ap, { deltaY: -800 });
          ap.scrollTop = 100;
          fireEvent.scroll(ap);
        });
        await act(async () => external.notify((target) => !!target.closest('[data-reader="reader-a"]')));
        expect(bp.scrollTop).toBe(500);
        expect(bv.positioningRevision).toBe(neighborRevision);
        expect(ap.scrollTop).toBe(100);
      } else {
        // Readability publishes the reader's activation to React state, so this
        // transition updates outside the renderer and needs act.
        await act(async () => {
          av.setReadable(false);
        });
        expect(av.getCapture()).toMatchObject({ anchorOffset: -900 });
        const replacement: OpenPaneRecord = { ...a, params: { ref: "shared" } };
        await act(async () => {
          if (action === "close") workspaceStore.getState().closePane(a.id);
          if (action === "reset") resetWorkspaceStoreForTests();
          if (action === "replacement") workspaceStore.setState({ panes: [replacement, b] });
        });
        expect(av.alive).toBe(false);
        expect(external.observedTargets().filter((target) => target === ap || ap.contains(target))).toEqual([]);
        expect(av.getCapture()).toBeUndefined();
        if (action !== "reset") {
          expect(portFor(b.id)).toBe(bp);
          expect(bv.alive).toBe(true);
          expect(bp.scrollTop).toBe(500);
        }
        if (action === "replacement") {
          const fresh = retainedTranscriptReadView(conversationPaneLifetime(replacement), "shared", "session");
          expect(fresh).not.toBe(av);
          const freshPort = portFor(a.id);
          expect(freshPort).not.toBe(ap);
          await act(async () => external.notify());
          await act(async () => {
            fireEvent.wheel(freshPort, { deltaY: -1000 });
            freshPort.scrollTop = 100;
            fireEvent.scroll(freshPort);
          });
          await act(async () => frames.release());
          await act(async () => external.notify());
          expect(freshPort.scrollTop).toBe(100);
          expect(document.activeElement?.getAttribute("data-view-anchor-id")).not.toBe("shared-current-entry");
        }
      }
    } finally {
      mounted.unmount();
      resetWorkspaceStoreForTests();
      resetConnectionStoreForTests();
      resetThreadsStoreForTests();
      resetTranscriptPagingForTests();
      external.restore();
      frames.restore();
      resetTranscriptViewRegistryForTests();
    }
  },
);

// Without retained-view supersession the committed reader replays -900 as -225.
test.each(["wheel", "touch", "scrollbar", "selection autoscroll", "native key"] as const)(
  "newer %s movement wins over held width reflow and remount",
  async (input) => {
    const scene = mountReaderScene(`newer-${input}`);
    try {
      await scene.start();
      expect(scene.port().scrollTop).toBe(900);
      await scene.holdReflow();
      const port = scene.port();
      await act(async () => {
        if (input === "wheel") fireEvent.wheel(port, { deltaY: -800 });
        if (input === "touch") {
          readerTouch(port, "touchstart", 100);
          readerTouch(port, "touchmove", 900);
        }
        if (input === "scrollbar" || input === "selection autoscroll") {
          fireEvent.pointerDown(port, { pointerType: "mouse", button: 0, buttons: 1, isPrimary: true });
          fireEvent.pointerMove(port, { pointerType: "mouse", button: -1, buttons: 1, isPrimary: true });
        }
        if (input === "native key") fireEvent.keyDown(port, { key: "PageUp" });
        port.scrollTop = 100;
        fireEvent.scroll(port);
      });
      await act(async () => scene.external.notify());
      expect(port.scrollTop).toBe(100);
      expect(scene.capture()).toMatchObject({ anchorId: "current-entry", anchorOffset: -100 });
      await act(async () => scene.remount());
      await act(async () => scene.external.notify());
      expect(scene.port().scrollTop).toBe(100);
      expect(scene.port().querySelector('[data-view-anchor-id="current-entry"]')?.textContent).toContain("current");
    } finally {
      scene.dispose();
      resetTranscriptViewRegistryForTests();
    }
  },
);

// jsdom supplies no default key scrolling, so movement is explicit and signed.
test.each([
  { name: "Space", key: " ", shiftKey: false, before: 100, newer: 250, height: 1600 },
  { name: "Shift-Space", key: " ", shiftKey: true, before: 900, newer: 100, height: 700 },
  { name: "PageDown", key: "PageDown", shiftKey: false, before: 100, newer: 250, height: 1600 },
  { name: "PageUp", key: "PageUp", shiftKey: false, before: 900, newer: 100, height: 700 },
])(
  "newer native $name paging wins over held width reflow and remount",
  async ({ name, key, shiftKey, before, newer, height }) => {
    const scene = mountReaderScene(`native-paging-${name}`);
    try {
      await scene.start(before);
      // Forward scrolling retains ordinary partial-row measurement compensation.
      await scene.holdReflow(height);
      const port = scene.port();
      const revision = scene.view.positioningRevision;
      await act(async () => {
        fireEvent.keyDown(port, { key, code: key === " " ? "Space" : key, shiftKey });
        expect(scene.view.positioningRevision).toBeGreaterThan(revision);
        port.scrollTop = newer;
        fireEvent.scroll(port);
      });
      await act(async () => scene.external.notify());
      expect(port.scrollTop).toBe(newer);
      expect(scene.capture()).toMatchObject({ anchorId: "current-entry", anchorOffset: -newer });
      await act(async () => scene.remount());
      await act(async () => scene.external.notify());
      expect(scene.port().scrollTop).toBe(newer);
      expect(scene.port().querySelector('[data-view-anchor-id="current-entry"]')?.textContent).toContain("current");
    } finally {
      scene.dispose();
      resetTranscriptViewRegistryForTests();
    }
  },
);

// A restored reader keeps anchorToEnd off while its placement is retained. A
// row above it growing writes past the uncommitted sizer's end; the browser
// clamps that write, and VirtualList completes it after the sizer commits.
test("a retained reader completes a clamped write when a row above it grows", async () => {
  const scene = await act(async () =>
    mountReaderScene("retained-clamped-growth", [300, 300, 300, 300, 300], {
      estimate: 300,
      viewportHeight: 500,
    }),
  );
  const row3 = () => scene.port().querySelector('[data-index="3"]')?.getBoundingClientRect().top;
  try {
    await scene.start(900);
    await act(async () => scene.remount());
    await act(async () => scene.frames.release());
    await act(async () => scene.external.notify());
    expect(scene.port().scrollTop).toBe(900);
    expect(row3()).toBe(0);
    expect(scene.layout().virtualizer.options.anchorTo).not.toBe("end");
    scene.geometry.rowHeights[0] = 1300;
    await act(async () => scene.external.notify());
    await act(async () => scene.frames.release());
    expect(scene.port().scrollTop).toBe(1900);
    expect(scene.port().scrollHeight).toBe(2500);
    expect(row3()).toBe(0);
  } finally {
    scene.dispose();
    resetTranscriptViewRegistryForTests();
  }
});

test.each([
  ...["button", "summary", "editor", "editable", "prevented", "composing", "ctrl", "alt", "meta", "nested"].map(
    (input) => ({
      name: `Space on ${input}`,
      input,
      key: " ",
      keyCode: 32,
    }),
  ),
  { name: "Space IME commit", input: "IME commit", key: " ", keyCode: 229 },
  { name: "PageUp IME commit", input: "IME commit", key: "PageUp", keyCode: 229 },
])("$name without viewport movement preserves pending reflow", async ({ input, key, keyCode }) => {
  const scene = mountReaderScene(`non-scrolling-space-${input}`);
  try {
    await scene.start();
    const port = scene.port();
    const holder = document.createElement("div");
    holder.innerHTML =
      input === "button"
        ? '<button type="button"><span>Activate</span></button>'
        : input === "summary"
          ? "<details><summary><span>Expand</span></summary></details>"
          : input === "editor"
            ? "<textarea>keep text</textarea>"
            : input === "editable"
              ? '<div contenteditable="true"><span>keep text</span></div>'
              : "<div>Reader content</div>";
    port.appendChild(holder);
    const target = holder.querySelector<HTMLElement>("span, textarea, div");
    if (!target) throw new Error("Space control target is missing");
    if (input === "nested") {
      target.style.overflowY = "auto";
      Object.defineProperties(target, {
        scrollHeight: { value: 1000 },
        clientHeight: { value: 100 },
        scrollTop: { writable: true, value: 500 },
      });
    }
    if (input === "prevented") target.addEventListener("keydown", (event) => event.preventDefault());
    const editor = screen.getByRole("textbox", { name: "Neighbor editor" }) as HTMLTextAreaElement;
    editor.focus();
    editor.setSelectionRange(5, 9);
    await scene.holdReflow();
    const revision = scene.view.positioningRevision;
    await act(async () => {
      fireEvent.keyDown(target, {
        key,
        code: key === " " ? "Space" : key,
        keyCode,
        isComposing: input === "composing",
        ctrlKey: input === "ctrl",
        altKey: input === "alt",
        metaKey: input === "meta",
      });
      scene.external.notify();
    });
    expect(scene.view.positioningRevision).toBe(revision);
    expect(port.scrollTop).toBe(225);
    expect(document.activeElement).toBe(editor);
    expect([editor.selectionStart, editor.selectionEnd]).toEqual([5, 9]);
    holder.remove();
  } finally {
    scene.dispose();
    resetTranscriptViewRegistryForTests();
  }
});

test.each(["selection", "Tab", "editor", "modifier", "horizontal wheel", "ctrl wheel", "nested wheel"] as const)(
  "%s without viewport movement preserves pending reflow and outside focus",
  async (input) => {
    const scene = mountReaderScene(`non-reader-${input}`);
    try {
      await scene.start();
      const port = scene.port();
      const editor = screen.getByRole("textbox", { name: "Neighbor editor" }) as HTMLTextAreaElement;
      editor.focus();
      editor.setSelectionRange(5, 9);
      await scene.holdReflow();
      await act(async () => {
        if (input === "selection") {
          fireEvent.pointerDown(port, { pointerType: "mouse", button: 0, buttons: 1, isPrimary: true });
          fireEvent.pointerMove(port, { pointerType: "mouse", button: -1, buttons: 1, isPrimary: true });
        }
        if (input === "Tab") fireEvent.keyDown(port, { key: "Tab" });
        if (input === "editor") fireEvent.keyDown(editor, { key: "ArrowUp" });
        if (input === "modifier") fireEvent.keyDown(port, { key: "ArrowUp", ctrlKey: true });
        if (input === "horizontal wheel") fireEvent.wheel(port, { deltaX: 800, deltaY: 0 });
        if (input === "ctrl wheel") fireEvent.wheel(port, { deltaY: -800, ctrlKey: true });
        if (input === "nested wheel") {
          const inner = document.createElement("div");
          inner.style.overflowY = "auto";
          Object.defineProperties(inner, {
            scrollHeight: { value: 1000 },
            clientHeight: { value: 100 },
            scrollTop: { writable: true, value: 500 },
          });
          port.appendChild(inner);
          fireEvent.wheel(inner, { deltaY: -50 });
          inner.remove();
        }
        scene.external.notify();
      });
      expect(port.scrollTop).toBe(225);
      expect(document.activeElement).toBe(editor);
      expect([editor.selectionStart, editor.selectionEnd]).toEqual([5, 9]);
    } finally {
      scene.dispose();
      resetTranscriptViewRegistryForTests();
    }
  },
);

test("upward wheel reaching top before passive handler wins over held width reflow", async () => {
  const scene = mountReaderScene("wheel-top-before-handler");
  try {
    await scene.start();
    expect(scene.port().scrollTop).toBe(900);
    await scene.holdReflow();
    const port = scene.port();
    const revision = scene.view.positioningRevision;
    await act(async () => {
      port.scrollTop = 0;
      fireEvent.wheel(port, { deltaY: -900 });
      expect(scene.view.positioningRevision).toBeGreaterThan(revision);
      fireEvent.scroll(port);
    });
    await act(async () => scene.external.notify());
    expect(port.scrollTop).toBe(0);
    expect(scene.capture()).toMatchObject({ anchorId: "current-entry", anchorOffset: 0 });
    await act(async () => scene.remount());
    await act(async () => scene.external.notify());
    expect(scene.port().scrollTop).toBe(0);
    expect(scene.capture()).toMatchObject({ anchorId: "current-entry", anchorOffset: 0 });
  } finally {
    scene.dispose();
    resetTranscriptViewRegistryForTests();
  }
});

test.each([
  { name: "stationary outward wheel at top", start: 0, wantScrollTop: 0 },
  { name: "nested scroller wheel after top drop", start: 900, wantScrollTop: 225 },
  { name: "ctrl wheel after top drop", start: 900, wantScrollTop: 225 },
  { name: "shift wheel after top drop", start: 900, wantScrollTop: 225 },
  { name: "horizontal wheel after top drop", start: 900, wantScrollTop: 225 },
] as const)("$name preserves pending width reflow", async ({ name, start, wantScrollTop }) => {
  const scene = mountReaderScene(`wheel-top-control-${name}`);
  try {
    await scene.start(start);
    const port = scene.port();
    expect(port.scrollTop).toBe(start);
    await scene.holdReflow();
    const revision = scene.view.positioningRevision;
    await act(async () => {
      if (name === "stationary outward wheel at top") {
        fireEvent.wheel(port, { deltaY: -900 });
      } else if (name === "nested scroller wheel after top drop") {
        const inner = document.createElement("div");
        inner.style.overflowY = "auto";
        Object.defineProperties(inner, {
          scrollHeight: { value: 1000 },
          clientHeight: { value: 100 },
          scrollTop: { writable: true, value: 500 },
        });
        port.appendChild(inner);
        port.scrollTop = 0;
        fireEvent.wheel(inner, { deltaY: -900 });
        inner.remove();
      } else if (name === "ctrl wheel after top drop") {
        port.scrollTop = 0;
        fireEvent.wheel(port, { deltaY: -900, ctrlKey: true });
      } else if (name === "shift wheel after top drop") {
        port.scrollTop = 0;
        fireEvent.wheel(port, { deltaY: -900, shiftKey: true });
      } else if (name === "horizontal wheel after top drop") {
        port.scrollTop = 0;
        fireEvent.wheel(port, { deltaX: -900, deltaY: 0 });
      }
      scene.external.notify();
    });
    expect(scene.view.positioningRevision).toBe(revision);
    expect(port.scrollTop).toBe(wantScrollTop);
  } finally {
    scene.dispose();
    resetTranscriptViewRegistryForTests();
  }
});

// description: a call with a stated intent projects as an ordinary item
// entry at the tool-call levels; an intent-less call projects as a
// "critical" entry (projector.ts's decisionFor), which never folds.
function toolItem(id: string, toolName: string, status = "completed"): ItemModel {
  return {
    id,
    turnId: "t1",
    type: "commandExecution",
    text: "",
    toolName,
    status,
    description: `Look at ${id}`,
    output: "ok",
  } as ItemModel;
}

// The item-level rows the body renders, derived from a real projection so
// folding and grouping are decided by the same code the transcript uses.
function turnProjection(
  items: ItemModel[],
  status: string,
  eligibleDisclosureIds: readonly string[] = [],
): TranscriptProjection {
  const source: TurnModel = { id: "t1", status, items } as TurnModel;
  const entries: ProjectedEntry[] = items.map((item, sourceIndex) => ({
    kind: "item",
    id: item.id,
    turnId: "t1",
    sourceIndex,
    item,
    isMessage: false,
  }));
  return {
    turns: [{ id: "t1", source, entries, visibleItems: items }],
    metadata: {},
    eligibleDisclosureIds,
  } as unknown as TranscriptProjection;
}

function turnRows(items: ItemModel[], status: string): readonly TranscriptBodyRow[] {
  return transcriptRowsForProjection(turnProjection(items, status));
}

// roborev on PR #947: TurnBlock renders a folded run under ONE anchor
// (run:<first entry>), so the anchor registry must advertise that anchor -
// not the three entry ids no element carries while the run is closed - or a
// restore after a remount looks for an id that is not in the DOM.
test("a settled run of quiet tool calls registers one anchor under the run id", () => {
  const items = [toolItem("a", "read_file"), toolItem("b", "read_file"), toolItem("c", "glob")];
  const anchors = transcriptAnchorEntriesForRows(turnRows(items, "completed"));
  // members: the ids the run stands in for, so a focus or scroll position
  // captured on the second or third call still resolves to the run.
  expect(anchors).toEqual([
    { id: "run:a", sourceIndex: 0, index: 0, isMessage: false, sourceItemId: "a", members: ["a", "b", "c"] },
  ]);
});

test("a capture on a later Intent action resolves to the run its calls fold into", () => {
  const items = [
    { ...toolItem("a", "read_file"), transcriptKey: "key-a" },
    { ...toolItem("b", "read_file"), transcriptKey: "key-b" },
    { ...toolItem("c", "glob"), transcriptKey: "key-c" },
  ];
  const anchors = transcriptAnchorEntriesForRows(turnRows(items, "completed"));
  // Intent names an action `intent:<item id>` while the run's anchor is keyed
  // by its first call's item id, so each member answers to both identities.
  expect(anchors).toEqual([
    {
      id: "run:a",
      sourceIndex: 0,
      index: 0,
      isMessage: false,
      sourceItemId: "a",
      members: ["key-a", "a", "key-b", "b", "key-c", "c"],
    },
  ]);
  const positions = anchors.map((anchor) => ({ ...anchor, offset: 0 }));
  expect(positionForAnchor({ id: "intent:b", sourceIndex: 1 }, positions)?.id).toBe("run:a");
});

test("a live turn registers every entry, matching the rows TurnBlock renders while the agent works", () => {
  const items = [toolItem("a", "read_file"), toolItem("b", "read_file"), toolItem("c", "glob")];
  const anchors = transcriptAnchorEntriesForRows(turnRows(items, "inProgress"));
  expect(anchors.map((anchor) => anchor.id)).toEqual(["a", "b", "c"]);
});

test("a tool with no fold policy keeps its own anchor and breaks the run", () => {
  const items = [
    toolItem("a", "read_file"),
    toolItem("b", "mcp_deploy"),
    toolItem("c", "read_file"),
    toolItem("d", "glob"),
  ];
  const anchors = transcriptAnchorEntriesForRows(turnRows(items, "completed"));
  expect(anchors.map((anchor) => anchor.id)).toEqual(["a", "b", "c", "d"]);
});

// roborev on PR #947 (round five): the Full-view baseline clears stale closed
// choices only for ids in the eligible inventory, and the projector's inventory
// knows source item ids, not the run:<first> ids ToolRunGroup mints.
test("a settled run's disclosure id joins the Full-baseline inventory; a live turn adds none", () => {
  const items = [toolItem("a", "read_file"), toolItem("b", "read_file"), toolItem("c", "glob")];
  // The inventory is the projector's eligible item keys plus the ids the
  // rendered rows own; a settled run owns its folded id, a live turn owns none.
  const inventory = (status: string) => {
    const projection = turnProjection(items, status, ["a", "b", "c"]);
    return transcriptEligibleDisclosureIdsForRows(transcriptRowsForProjection(projection), projection);
  };
  // The run owns its folded id, and each member owns the body id its renderer
  // keys by plus the summary id a command execution adds.
  expect(inventory("completed")).toEqual(["run:a", "a", "summary:a", "b", "summary:b", "c", "summary:c"]);
  expect(inventory("inProgress").some((id) => id.startsWith("run:"))).toBe(false);
});

// The behaviour that inventory buys: close a folded run in Full, leave Full,
// come back - Full's "everything open" baseline reopens it.
test("re-entering Full view reopens a run the reader closed there", () => {
  const items = [
    { id: "u", turnId: "t1", type: "userMessage", text: "look around", status: "completed" },
    toolItem("a", "read_file"),
    toolItem("b", "read_file"),
    toolItem("c", "glob"),
  ] as ItemModel[];
  const model = {
    ref: "preview:runs",
    threadId: "thread_runs",
    name: "Runs",
    status: { type: "idle" },
    modelProvider: "preview",
    model: "preview-model",
    askPending: false,
    pendingEscalations: [],
    turns: [{ id: "t1", status: "completed", items }],
  } as unknown as ThreadModel;
  const preset = (level: "tools" | "full") => makeTranscriptDisplayConfig({ kind: "preset", level });
  const view = (level: "tools" | "full") => (
    <TranscriptBody model={model} config={preset(level)} surface="preview" disclosureScope="preview:runs" />
  );
  const { rerender } = render(view("full"));
  const run = () => screen.getByTestId("tool-run") as HTMLDetailsElement;
  expect(run().open).toBe(true);
  const summary = run().querySelector("summary");
  if (summary === null) throw new Error("the run rendered no summary");
  fireEvent.click(summary);
  expect(run().open).toBe(false);
  rerender(view("tools"));
  rerender(view("full"));
  expect(run().open).toBe(true);
});

// The quiet-yield fixture both disclosure tests below share: a lone wake turn
// renders as items, so an adjacent second quiet turn is what coalesces into
// the group whose members the baseline has to reach.
const quiet = (id: string): ItemModel => ({
  id,
  turnId: "t1",
  type: "systemMessage",
  text: "",
  status: "completed",
  eventKind: "quiet_yield",
});
const quietThought: ItemModel = {
  id: "thought_1",
  turnId: "t1",
  type: "reasoning",
  text: "",
  status: "completed",
  reasoningSummaries: [["Checking whether the build is still running."]],
};
const quietGroup = () => screen.getByTestId("quiet-yield-group") as HTMLDetailsElement;
const quietMember = () => screen.getByTestId("quiet-yield-group-body").querySelector("details") as HTMLDetailsElement;
const quietModel = (turns: ThreadModel["turns"]) =>
  ({
    ...makeTranscriptPreviewModel(),
    ref: "preview:quiet",
    threadId: "thread_quiet",
    name: "Quiet",
    turns,
  }) as ThreadModel;

// The same inventory rule for a quiet-yield group: its members render inside
// the group's own disclosure, so Full's baseline only reaches them when the
// row contributes their stable keys.
test("re-entering Full view reopens a thought the reader closed inside a quiet-yield group", () => {
  const model = quietModel([
    { id: "t1", status: "completed", items: [quietThought, quiet("quiet_1")] },
    { id: "t2", status: "completed", items: [quiet("quiet_2")] },
  ] as ThreadModel["turns"]);
  const view = (level: "tools" | "full") => (
    <TranscriptBody
      model={model}
      config={makeTranscriptDisplayConfig({ kind: "preset", level })}
      surface="preview"
      disclosureScope="preview:quiet"
    />
  );
  const { rerender } = render(view("full"));
  const groupSummary = quietGroup().querySelector("summary");
  if (groupSummary === null) throw new Error("the quiet-yield group rendered no summary");
  fireEvent.click(groupSummary);
  expect(quietGroup().open).toBe(true);
  // The group's own disclosure opts out of the baseline, so its members are
  // the only test of the inventory.
  expect(quietMember().open).toBe(true);
  const memberSummary = quietMember().querySelector("summary");
  if (memberSummary === null) throw new Error("the nested thought rendered no summary");
  fireEvent.click(memberSummary);
  expect(quietMember().open).toBe(false);

  rerender(view("tools"));
  rerender(view("full"));

  expect(quietGroup().open).toBe(true);
  expect(quietMember().open).toBe(true);
});

// A close made after Full's baseline started is the reader's current choice,
// not stale state the next inventory refresh may discard.
test("a quiet-yield member the reader closes after entering Full stays closed", () => {
  const later: ItemModel = { id: "u2", turnId: "t3", type: "userMessage", text: "again", status: "completed" };
  const config = makeTranscriptDisplayConfig({ kind: "preset", level: "full" });
  const body = (turns: ThreadModel["turns"]) => (
    <TranscriptBody model={quietModel(turns)} config={config} surface="preview" disclosureScope="preview:quiet" />
  );
  const firstTurns = [
    { id: "t1", status: "completed", items: [quietThought, quiet("quiet_1")] },
    { id: "t2", status: "completed", items: [quiet("quiet_2")] },
  ] as ThreadModel["turns"];
  const { rerender } = render(body(firstTurns));
  const groupSummary = quietGroup().querySelector("summary");
  if (groupSummary === null) throw new Error("the quiet-yield group rendered no summary");
  fireEvent.click(groupSummary);
  const memberSummary = quietMember().querySelector("summary");
  if (memberSummary === null) throw new Error("the nested thought rendered no summary");
  fireEvent.click(memberSummary);
  expect(quietMember().open).toBe(false);

  // A later turn joins the rendered transcript, so the Full inventory is
  // re-established mid-view.
  rerender(body([...firstTurns, { id: "t3", status: "completed", items: [later] }] as ThreadModel["turns"]));

  expect(quietMember().open).toBe(false);
});

// Leaving Full must not shut a quiet-yield member the reader never touched: the
// closed baseline belongs to the disclosures Full itself opened, and a thought
// whose own preset keeps it open (Custom with "Thinking open by default") is
// not one of them.
test("a quiet-yield member the reader never toggled stays open when leaving Full", () => {
  const fullConfig = makeTranscriptDisplayConfig({ kind: "preset", level: "full" });
  const customConfig = makeTranscriptDisplayConfig({
    kind: "custom",
    toolIntent: true,
    toolCalls: true,
    reasoning: true,
    expandByDefault: false,
    thinkingOpenByDefault: true,
  });
  const turns = [
    { id: "t1", status: "completed", items: [quietThought, quiet("quiet_1")] },
    { id: "t2", status: "completed", items: [quiet("quiet_2")] },
  ] as ThreadModel["turns"];
  const view = (config: ReturnType<typeof makeTranscriptDisplayConfig>) => (
    <TranscriptBody model={quietModel(turns)} config={config} surface="preview" disclosureScope="preview:quiet" />
  );
  const { rerender } = render(view(fullConfig));
  const groupSummary = quietGroup().querySelector("summary");
  if (groupSummary === null) throw new Error("the quiet-yield group rendered no summary");
  fireEvent.click(groupSummary);
  expect(quietMember().open).toBe(true);

  rerender(view(customConfig));

  expect(quietMember().open).toBe(true);
});

test("an expanded tool run keeps the reading call in place when an older page prepends into it", async () => {
  const geometry: TranscriptTestGeometry = {
    width: 500,
    viewportHeight: 400,
    rowHeights: [640, 1000, 0],
    entryBoxes: {
      '[data-view-anchor-id="b"]': { top: 100, height: 40 },
      '[data-view-anchor-id="c"]': { top: 200, height: 40 },
      '[data-view-anchor-id="d"]': { top: 300, height: 40 },
    },
  };
  const mounted = await mountReadingBodyTracked({
    geometry,
    turns: [turnWithItems(["b", "c", "d"], (id) => toolItem(id, "read_file"))],
    config: makeTranscriptDisplayConfig({
      kind: "custom",
      toolIntent: true,
      toolCalls: true,
      reasoning: false,
      expandByDefault: false,
      thinkingOpenByDefault: false,
    }),
    disclosureScope: "run-prepend",
    viewId: "run-prepend",
  });
  await act(async () => mounted.notify());
  const summary = screen.getByTestId("tool-run").querySelector("summary");
  if (summary === null) throw new Error("the run rendered no summary");
  fireEvent.click(summary);
  await act(async () => mounted.notify());
  const port = mounted.port();
  // An open run mounts its members, so the reader's line can resolve to the
  // surviving call rather than only the run's summary.
  expect(port.querySelector('[data-view-anchor-id="b"]')).not.toBeNull();
  await act(async () => {
    port.scrollTop = 120;
    fireEvent.scroll(port);
  });
  expect(port.querySelector<HTMLElement>('[data-view-anchor-id="b"]')?.getBoundingClientRect().top).toBe(-20);

  // The older page inserts a call ahead of b inside the same open run.
  geometry.entryBoxes = {
    '[data-view-anchor-id="a"]': { top: 60, height: 40 },
    '[data-view-anchor-id="b"]': { top: 140, height: 40 },
    '[data-view-anchor-id="c"]': { top: 240, height: 40 },
    '[data-view-anchor-id="d"]': { top: 340, height: 40 },
  };
  geometry.rowHeights = [680, 0];
  mounted.rerender({ turns: [turnWithItems(["a", "b", "c", "d"], (id) => toolItem(id, "read_file"))] });
  await act(async () => mounted.notify());
  expect(port.querySelector('[data-view-anchor-id="run:a"]')).not.toBeNull();
  expect(port.scrollTop).toBe(160);
  expect(port.querySelector<HTMLElement>('[data-view-anchor-id="b"]')?.getBoundingClientRect().top).toBe(-20);
});

test("an expanded tool run keeps the reading call when the prepend also inserts a turn above it", async () => {
  const geometry: TranscriptTestGeometry = {
    width: 500,
    viewportHeight: 400,
    rowHeights: [640, 0],
    entryBoxes: {
      '[data-view-anchor-id="b"]': { top: 100, height: 40 },
      '[data-view-anchor-id="c"]': { top: 200, height: 40 },
      '[data-view-anchor-id="d"]': { top: 300, height: 40 },
    },
  };
  const mounted = await mountReadingBodyTracked({
    geometry,
    turns: [turnWithItems(["b", "c", "d"], (id) => toolItem(id, "read_file"))],
    config: makeTranscriptDisplayConfig({
      kind: "custom",
      toolIntent: true,
      toolCalls: true,
      reasoning: false,
      expandByDefault: false,
      thinkingOpenByDefault: false,
    }),
    disclosureScope: "run-prepend-shift",
    viewId: "run-prepend-shift",
  });
  await act(async () => mounted.notify());
  const summary = screen.getByTestId("tool-run").querySelector("summary");
  if (summary === null) throw new Error("the run rendered no summary");
  fireEvent.click(summary);
  await act(async () => mounted.notify());
  const port = mounted.port();
  expect(port.querySelector('[data-view-anchor-id="b"]')).not.toBeNull();
  await act(async () => {
    port.scrollTop = 120;
    fireEvent.scroll(port);
  });
  expect(port.querySelector<HTMLElement>('[data-view-anchor-id="b"]')?.getBoundingClientRect().top).toBe(-20);

  // The older page inserts a whole turn above the run and a call ahead of b
  // inside it, so the run's row moves to a new index as well as growing.
  geometry.entryBoxes = {
    '[data-view-anchor-id="a"]': { top: 60, height: 40 },
    '[data-view-anchor-id="b"]': { top: 140, height: 40 },
    '[data-view-anchor-id="c"]': { top: 240, height: 40 },
    '[data-view-anchor-id="d"]': { top: 340, height: 40 },
  };
  geometry.rowHeights = [200, 680, 0];
  mounted.rerender({
    turns: [readingRow("head"), turnWithItems(["a", "b", "c", "d"], (id) => toolItem(id, "read_file"))],
  });
  await act(async () => mounted.notify());
  // The second frame carries the inserted turn's measured height into the
  // list, so the restore lands on real geometry rather than its estimate.
  await act(async () => mounted.notify());
  expect(port.querySelector('[data-view-anchor-id="run:a"]')).not.toBeNull();
  // The inserted turn above the run moves it down by its 200px, and the 40px
  // call inserted above b is the extra displacement the reading point pays.
  expect(port.scrollTop).toBe(360);
  expect(port.querySelector<HTMLElement>('[data-view-anchor-id="b"]')?.getBoundingClientRect().top).toBe(-20);
});

test("an expanded system notice group keeps the reading notice when an older page prepends into it", async () => {
  const geometry: TranscriptTestGeometry = {
    width: 500,
    viewportHeight: 400,
    rowHeights: [200, 640],
    entryBoxes: {
      '[data-view-anchor-id="s2"]': { top: -100, height: 40 },
      '[data-view-anchor-id="system-group-member:s2"]': { top: -100, height: 40 },
      '[data-view-anchor-id="system-group-member:s3"]': { top: 40, height: 40 },
      '[data-view-anchor-id="system-group-member:s4"]': { top: 140, height: 40 },
    },
  };
  const mounted = await mountReadingBodyTracked({
    geometry,
    turns: [headTurn(), turnWithItems(["s2", "s3", "s4"], noticeItem)],
    config: makeTranscriptDisplayConfig({ kind: "preset", level: "full" }, { systemEvents: true }),
    disclosureScope: "notice-prepend",
    viewId: "notice-prepend",
  });
  await act(async () => mounted.notify());
  const group = screen.getByTestId("system-notice-group") as HTMLDetailsElement;
  if (!group.open) {
    const summary = group.querySelector(":scope > summary");
    if (summary === null) throw new Error("the notice group rendered no summary");
    fireEvent.click(summary);
    await act(async () => mounted.notify());
  }
  const port = mounted.port();
  // An open group anchors every notice, so the reader's line can resolve to
  // the notice rather than only the group's summary.
  expect(port.querySelector('[data-view-anchor-id="system-group-member:s3"]')).not.toBeNull();
  await act(async () => {
    port.scrollTop = 260;
    fireEvent.scroll(port);
  });
  const readingNotice = () => port.querySelector<HTMLElement>('[data-view-anchor-id="system-group-member:s3"]');
  expect(readingNotice()?.getBoundingClientRect().top).toBe(-20);
  expect(captureTranscriptView("notice-prepend")).toMatchObject({
    anchorId: "system-group-member:s3",
    anchorOffset: -20,
  });

  // The older page inserts a notice ahead of the group's leader.
  geometry.entryBoxes = {
    '[data-view-anchor-id="system-group-member:s2"]': { top: 40, height: 40 },
    '[data-view-anchor-id="system-group-member:s3"]': { top: 140, height: 40 },
    '[data-view-anchor-id="system-group-member:s4"]': { top: 240, height: 40 },
  };
  geometry.rowHeights = [200, 740];
  mounted.rerender({ turns: [headTurn(), turnWithItems(["s1", "s2", "s3", "s4"], noticeItem)] });
  await act(async () => mounted.notify());
  await act(async () => mounted.notify());
  expect(port.querySelector('[data-view-anchor-id="s1"]')).not.toBeNull();
  expect((screen.getByTestId("system-notice-group") as HTMLDetailsElement).open).toBe(true);
  expect(readingNotice()).not.toBeNull();
  expect(port.scrollTop).toBe(360);
  expect(readingNotice()?.getBoundingClientRect().top).toBe(-20);
});

test("an expanded system notice group keeps the first notice when an older page prepends into it", async () => {
  const geometry: TranscriptTestGeometry = {
    width: 500,
    viewportHeight: 400,
    rowHeights: [200, 640],
    entryBoxes: {
      // The summary anchor wraps the whole group. Before the first notice has
      // an anchor of its own it wears the notice's id, so the members-qualified
      // selector measures it at the group's top in both shapes.
      '[data-view-anchor-id="s2"][data-view-anchor-members]': { top: 0, height: 640 },
      '[data-view-anchor-id="system-group-member:s2"]': { top: 40, height: 40 },
      '[data-view-anchor-id="system-group-member:s3"]': { top: 140, height: 40 },
      '[data-view-anchor-id="system-group-member:s4"]': { top: 240, height: 40 },
    },
  };
  const mounted = await mountReadingBodyTracked({
    geometry,
    turns: [headTurn(), turnWithItems(["s2", "s3", "s4"], noticeItem)],
    config: makeTranscriptDisplayConfig({ kind: "preset", level: "full" }, { systemEvents: true }),
    disclosureScope: "notice-first-prepend",
    viewId: "notice-first-prepend",
  });
  await act(async () => mounted.notify());
  const group = screen.getByTestId("system-notice-group") as HTMLDetailsElement;
  if (!group.open) {
    const summary = group.querySelector(":scope > summary");
    if (summary === null) throw new Error("the notice group rendered no summary");
    fireEvent.click(summary);
    await act(async () => mounted.notify());
  }
  const port = mounted.port();
  await act(async () => {
    port.scrollTop = 260;
    fireEvent.scroll(port);
  });

  // The older page inserts a notice ahead of the group's leader, growing the
  // group. Keeping the first notice at its own reading point must scroll by
  // exactly the inserted notice's height, never also by the summary above it.
  geometry.entryBoxes = {
    // The plain ids measure the pre-fix DOM, where only notices after the
    // leader carry an anchor; the prefixed ids measure the fixed DOM.
    '[data-view-anchor-id="s2"]': { top: 140, height: 40 },
    '[data-view-anchor-id="system-group-member:s2"]': { top: 140, height: 40 },
    '[data-view-anchor-id="s3"]': { top: 240, height: 40 },
    '[data-view-anchor-id="system-group-member:s3"]': { top: 240, height: 40 },
    '[data-view-anchor-id="s4"]': { top: 340, height: 40 },
    '[data-view-anchor-id="system-group-member:s4"]': { top: 340, height: 40 },
  };
  geometry.rowHeights = [200, 740];
  mounted.rerender({ turns: [headTurn(), turnWithItems(["s1", "s2", "s3", "s4"], noticeItem)] });
  await act(async () => mounted.notify());
  await act(async () => mounted.notify());
  expect(port.querySelector('[data-view-anchor-id="s1"]')).not.toBeNull();
  expect((screen.getByTestId("system-notice-group") as HTMLDetailsElement).open).toBe(true);
  expect(port.scrollTop).toBe(360);
  const readingNotice = () => port.querySelector<HTMLElement>('[data-view-anchor-id="system-group-member:s2"]');
  expect(readingNotice()).not.toBeNull();
  expect(readingNotice()?.getBoundingClientRect().top).toBe(-20);
});

test("an iOS momentum fling defers a notice group's regroup restore until it settles", async () => {
  const restoreUserAgent = installIosUserAgent();
  vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
  try {
    const geometry: TranscriptTestGeometry = {
      width: 500,
      viewportHeight: 400,
      rowHeights: [200, 640],
      entryBoxes: {
        '[data-view-anchor-id="s2"]': { top: -100, height: 40 },
        '[data-view-anchor-id="system-group-member:s2"]': { top: -100, height: 40 },
        '[data-view-anchor-id="system-group-member:s3"]': { top: 40, height: 40 },
        '[data-view-anchor-id="system-group-member:s4"]': { top: 140, height: 40 },
      },
    };
    const mounted = await mountReadingBodyTracked({
      geometry,
      turns: [headTurn(), turnWithItems(["s2", "s3", "s4"], noticeItem)],
      config: makeTranscriptDisplayConfig({ kind: "preset", level: "full" }, { systemEvents: true }),
      disclosureScope: "notice-momentum",
      viewId: "notice-momentum",
    });
    await act(async () => mounted.notify());
    const group = screen.getByTestId("system-notice-group") as HTMLDetailsElement;
    if (!group.open) {
      const summary = group.querySelector(":scope > summary");
      if (summary === null) throw new Error("the notice group rendered no summary");
      fireEvent.click(summary);
      await act(async () => mounted.notify());
    }
    const port = mounted.port();
    await act(async () => {
      port.scrollTop = 260;
      fireEvent.scroll(port);
    });
    fireEvent.touchStart(port);
    fireEvent.touchEnd(port);
    await act(async () => {
      port.scrollTop = 300;
      fireEvent.scroll(port);
    });

    // The older page inserts a notice ahead of the group's leader while the
    // finger's momentum is still carrying the reader forward.
    geometry.entryBoxes = {
      '[data-view-anchor-id="system-group-member:s2"]': { top: 40, height: 40 },
      '[data-view-anchor-id="system-group-member:s3"]': { top: 140, height: 40 },
      '[data-view-anchor-id="system-group-member:s4"]': { top: 240, height: 40 },
    };
    geometry.rowHeights = [200, 740];
    mounted.rerender({ turns: [headTurn(), turnWithItems(["s1", "s2", "s3", "s4"], noticeItem)] });
    await act(async () => mounted.notify());
    await act(async () => mounted.notify());
    expect(port.scrollTop).toBe(300);

    await act(async () => vi.advanceTimersByTime(200));
    expect(port.scrollTop).toBe(400);
    expect(
      port.querySelector<HTMLElement>('[data-view-anchor-id="system-group-member:s3"]')?.getBoundingClientRect().top,
    ).toBe(-60);
  } finally {
    vi.useRealTimers();
    restoreUserAgent();
  }
});

test("an explicit index navigation supersedes a buffered iOS placement", async () => {
  const restoreUserAgent = installIosUserAgent();
  vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
  const scene = mountReaderScene("ios-index-navigation", [1600, 1000], { estimate: 96, viewportHeight: 400 });
  try {
    await scene.start(500);
    const port = scene.port();
    fireEvent.touchStart(port);
    fireEvent.touchEnd(port);
    await act(async () => {
      port.scrollTop = 520;
      fireEvent.scroll(port);
    });
    await act(async () => scene.layout().scrollToOffset(1400));
    expect(port.scrollTop).toBe(520);

    await act(async () => scene.flow().jumpToRow(0));
    expect(port.scrollTop).toBe(0);
    await act(async () => vi.advanceTimersByTime(200));
    expect(port.scrollTop).toBe(0);
  } finally {
    scene.dispose();
    vi.useRealTimers();
    restoreUserAgent();
  }
});

test("a separate older system notice group keeps the reading group mounted and its notice in place", async () => {
  const geometry = {
    width: 500,
    viewportHeight: 400,
    rowHeights: [200, 640],
    entryBoxes: {
      '[data-view-anchor-id="system-group-member:s4"]': { top: -100, height: 40 },
      '[data-view-anchor-id="system-group-member:s5"]': { top: 40, height: 40 },
      '[data-view-anchor-id="system-group-member:s6"]': { top: 140, height: 40 },
    },
  };
  const bridge = (): ItemModel => ({
    id: "bridge",
    turnId: "t1",
    type: "agentMessage",
    text: "between the notice groups",
    status: "completed",
  });
  const readingGroup = () =>
    screen
      .getAllByTestId("system-notice-group")
      .find(
        (group) => group.closest('[data-testid="transcript-row"]')?.getAttribute("data-row-id") === "system-group:s4",
      );
  const mounted = await mountReadingBodyTracked({
    geometry,
    turns: [
      headTurn(),
      { id: "t1", status: "completed", items: [noticeItem("s4"), noticeItem("s5"), noticeItem("s6")] },
    ],
    config: makeTranscriptDisplayConfig({ kind: "preset", level: "full" }, { systemEvents: true }),
    disclosureScope: "notice-separate-prepend",
    viewId: "notice-separate-prepend",
  });
  await act(async () => mounted.notify());
  const group = screen.getByTestId("system-notice-group") as HTMLDetailsElement;
  if (!group.open) {
    const summary = group.querySelector(":scope > summary");
    if (summary === null) throw new Error("the notice group rendered no summary");
    fireEvent.click(summary);
    await act(async () => mounted.notify());
  }
  const port = mounted.port();
  await act(async () => {
    port.scrollTop = 260;
    fireEvent.scroll(port);
  });
  const readingNotice = () => port.querySelector<HTMLElement>('[data-view-anchor-id="system-group-member:s5"]');
  expect(readingNotice()?.getBoundingClientRect().top).toBe(-20);
  expect(captureTranscriptView("notice-separate-prepend")).toMatchObject({
    anchorId: "system-group-member:s5",
    anchorOffset: -20,
  });
  const row = group.closest('[data-testid="transcript-row"]');
  expect(row?.getAttribute("data-row-id")).toBe("system-group:s4");

  // The older page inserts a second, older notice group in the same turn,
  // ahead of the group the reader is in. The inserted group shifts the
  // reading group's ordinal without changing its own members.
  geometry.entryBoxes = {
    '[data-view-anchor-id="system-group-member:s4"]': { top: 40, height: 40 },
    '[data-view-anchor-id="system-group-member:s5"]': { top: 140, height: 40 },
    '[data-view-anchor-id="system-group-member:s6"]': { top: 240, height: 40 },
  };
  geometry.rowHeights = [200, 240, 40, 640];
  mounted.rerender({
    turns: [
      headTurn(),
      {
        id: "t1",
        status: "completed",
        items: [
          noticeItem("s1"),
          noticeItem("s2"),
          noticeItem("s3"),
          bridge(),
          noticeItem("s4"),
          noticeItem("s5"),
          noticeItem("s6"),
        ],
      },
    ],
  });
  await act(async () => mounted.notify());
  await act(async () => mounted.notify());
  expect(readingGroup()).toBeDefined();
  expect((readingGroup() as HTMLDetailsElement).open).toBe(true);
  expect(readingGroup()?.closest('[data-testid="transcript-row"]')).toBe(row);
  expect(port.scrollTop).toBe(640);
  expect(readingNotice()?.getBoundingClientRect().top).toBe(-20);
});

test("an expanded intent group keeps the reading action when an older page prepends ahead of its leader", async () => {
  const geometry: TranscriptTestGeometry = {
    width: 500,
    viewportHeight: 400,
    rowHeights: [640, 0],
    entryBoxes: {
      '[data-view-anchor-id="intent:b"]': { top: 100, height: 40 },
      '[data-view-anchor-id="intent:c"]': { top: 200, height: 40 },
      '[data-view-anchor-id="intent:d"]': { top: 300, height: 40 },
    },
  };
  const mounted = await mountReadingBodyTracked({
    geometry,
    turns: [turnWithItems(["b", "c", "d"], (id) => toolItem(id, "read_file"))],
    config: makeTranscriptDisplayConfig({ kind: "preset", level: "intent" }),
    disclosureScope: "intent-leader-prepend",
    viewId: "intent-leader-prepend",
  });
  await act(async () => mounted.notify());
  expect((screen.getByTestId("intent-group") as HTMLDetailsElement).open).toBe(true);
  const port = mounted.port();
  // The open group anchors every action, so the reader's line resolves to
  // the action rather than only the group's summary.
  expect(port.querySelector('[data-view-anchor-id="intent:b"]')).not.toBeNull();
  await act(async () => {
    port.scrollTop = 120;
    fireEvent.scroll(port);
  });
  const readingAction = () => port.querySelector<HTMLElement>('[data-view-anchor-id="intent:b"]');
  expect(readingAction()?.getBoundingClientRect().top).toBe(-20);
  expect(captureTranscriptView("intent-leader-prepend")).toMatchObject({
    anchorId: "intent:b",
    anchorOffset: -20,
  });

  // The older page adds an action ahead of the group's leader. The group
  // row is keyed by that leader, so the virtual row key changes even though
  // the reader's action stays mounted and the group stays open.
  geometry.entryBoxes = {
    '[data-view-anchor-id="intent:a"]': { top: 40, height: 40 },
    '[data-view-anchor-id="intent:b"]': { top: 140, height: 40 },
    '[data-view-anchor-id="intent:c"]': { top: 240, height: 40 },
    '[data-view-anchor-id="intent:d"]': { top: 340, height: 40 },
  };
  geometry.rowHeights = [680, 0];
  mounted.rerender({ turns: [turnWithItems(["a", "b", "c", "d"], (id) => toolItem(id, "read_file"))] });
  await act(async () => mounted.notify());
  await act(async () => mounted.notify());
  expect(port.querySelector('[data-view-anchor-id="intent:a"]')).not.toBeNull();
  expect((screen.getByTestId("intent-group") as HTMLDetailsElement).open).toBe(true);
  expect(readingAction()).not.toBeNull();
  expect(port.scrollTop).toBe(160);
  expect(readingAction()?.getBoundingClientRect().top).toBe(-20);
});

test("a collapsed quiet-yield group keeps the reader's summary when an older page prepends into its leader", async () => {
  const geometry: TranscriptTestGeometry = {
    width: 500,
    viewportHeight: 400,
    rowHeights: [640, 0],
    entryBoxes: {
      '[data-view-anchor-id="item_turn_q1"]': { top: 100, height: 40 },
    },
  };
  const quietTurn = (id: string): TurnModel => ({
    id,
    status: "completed",
    items: [
      {
        id: `item_${id}`,
        turnId: id,
        type: "systemMessage",
        text: "quiet-sentinel",
        eventKind: "quiet_yield",
        status: "completed",
      },
    ],
  });
  const mounted = await mountReadingBodyTracked({
    geometry,
    turns: [quietTurn("turn_q1"), quietTurn("turn_q2")],
    config: makeTranscriptDisplayConfig({ kind: "preset", level: "full" }),
    disclosureScope: "quiet-summary-prepend",
    viewId: "quiet-summary-prepend",
  });
  await act(async () => mounted.notify());
  const port = mounted.port();
  const readingSummary = () => port.querySelector<HTMLElement>('[data-view-anchor-id="item_turn_q1"]');
  await act(async () => {
    port.scrollTop = 120;
    fireEvent.scroll(port);
  });
  expect(readingSummary()?.getBoundingClientRect().top).toBe(-20);
  expect(captureTranscriptView("quiet-summary-prepend")).toMatchObject({
    anchorId: "item_turn_q1",
    anchorOffset: -20,
  });
  expect((screen.getByTestId("quiet-yield-group") as HTMLDetailsElement).open).toBe(false);

  // The older page adds an earlier quiet yield to the same collapsed group.
  // The summary now wears the new leader's id while the capture still names
  // the old leader, which only exists as a member alias of the summary.
  geometry.entryBoxes = {
    '[data-view-anchor-id="item_turn_q0"]': { top: 100, height: 40 },
  };
  mounted.rerender({ turns: [quietTurn("turn_q0"), quietTurn("turn_q1"), quietTurn("turn_q2")] });
  await act(async () => mounted.notify());
  await act(async () => mounted.notify());

  const grown = screen.getByTestId("quiet-yield-group") as HTMLDetailsElement;
  expect(grown.closest('[data-testid="transcript-row"]')?.getAttribute("data-row-id")).toBe(
    "quiet-yield-group:item_turn_q0",
  );
  expect(grown.open).toBe(false);
  expect(port.scrollTop).toBe(120);
  expect(port.querySelector<HTMLElement>('[data-view-anchor-id="item_turn_q0"]')?.getBoundingClientRect().top).toBe(
    -20,
  );
});

test("a collapsed system notice group keeps the reader's summary when an older page prepends above it and into its leader", async () => {
  const geometry: TranscriptTestGeometry = {
    width: 500,
    viewportHeight: 400,
    rowHeights: [200, 640],
    entryBoxes: {
      '[data-view-anchor-id="s2"]': { top: 0, height: 40 },
    },
  };
  const head = (id: string): TurnModel => ({
    id,
    status: "completed",
    items: [{ id: `${id}-entry`, turnId: id, type: "userMessage", text: id, status: "completed" }],
  });
  const mounted = await mountReadingBodyTracked({
    geometry,
    turns: [head("head"), turnWithItems(["s2", "s3", "s4"], noticeItem)],
    config: makeTranscriptDisplayConfig(
      {
        kind: "custom",
        toolIntent: false,
        toolCalls: false,
        reasoning: false,
        expandByDefault: false,
        thinkingOpenByDefault: false,
      },
      { systemEvents: true },
    ),
    disclosureScope: "notice-summary-prepend",
    viewId: "notice-summary-prepend",
  });
  await act(async () => mounted.notify());
  const port = mounted.port();
  const readingSummary = () => port.querySelector<HTMLElement>('[data-view-anchor-id="s2"]');
  await act(async () => {
    port.scrollTop = 220;
    fireEvent.scroll(port);
  });
  expect(readingSummary()).not.toBeNull();
  expect(readingSummary()?.getBoundingClientRect().top).toBe(-20);
  expect(captureTranscriptView("notice-summary-prepend")).toMatchObject({
    anchorId: "s2",
    anchorOffset: -20,
  });
  expect((screen.getByTestId("system-notice-group") as HTMLDetailsElement).open).toBe(false);

  // The older page adds a whole turn above and an earlier notice into the
  // same collapsed group. The group's summary now wears the new leader's id
  // while the capture still names s2, which survives only as a member alias
  // of the enlarged group.
  geometry.entryBoxes = {
    '[data-view-anchor-id="s1"]': { top: 0, height: 40 },
  };
  geometry.rowHeights = [200, 200, 740];
  mounted.rerender({
    turns: [head("older"), head("head"), turnWithItems(["s1", "s2", "s3", "s4"], noticeItem)],
  });
  await act(async () => mounted.notify());
  await act(async () => mounted.notify());

  const grown = screen.getByTestId("system-notice-group") as HTMLDetailsElement;
  expect(grown.closest('[data-testid="transcript-row"]')?.getAttribute("data-row-id")).toBe("system-group:s1");
  expect(grown.open).toBe(false);
  const summary = port.querySelector<HTMLElement>('[data-view-anchor-id="s1"]');
  expect(summary).not.toBeNull();
  expect(port.scrollTop).toBe(420);
  expect(summary?.getBoundingClientRect().top).toBe(-20);
});

test("a collapsed system notice group does not resolve an old summary id the transcript no longer carries", async () => {
  const geometry: TranscriptTestGeometry = {
    width: 500,
    viewportHeight: 400,
    rowHeights: [200, 640],
    entryBoxes: {
      '[data-view-anchor-id="s2"]': { top: 0, height: 40 },
    },
  };
  const mounted = await mountReadingBodyTracked({
    geometry,
    turns: [headTurn(), turnWithItems(["s2", "s3", "s4"], noticeItem)],
    config: makeTranscriptDisplayConfig(
      {
        kind: "custom",
        toolIntent: false,
        toolCalls: false,
        reasoning: false,
        expandByDefault: false,
        thinkingOpenByDefault: false,
      },
      { systemEvents: true },
    ),
    disclosureScope: "notice-summary-dropped",
    viewId: "notice-summary-dropped",
  });
  await act(async () => mounted.notify());
  const port = mounted.port();
  await act(async () => {
    port.scrollTop = 220;
    fireEvent.scroll(port);
  });
  expect(captureTranscriptView("notice-summary-dropped")).toMatchObject({
    anchorId: "s2",
    anchorOffset: -20,
  });

  // The older page replaces the group's leader and drops s2 outright, so no
  // row in the new plan carries the captured id, not even as a member
  // alias: the restore must not claim the new summary for it.
  geometry.entryBoxes = {
    '[data-view-anchor-id="s1"]': { top: 0, height: 40 },
  };
  geometry.rowHeights = [200, 740];
  mounted.rerender({ turns: [headTurn(), turnWithItems(["s1", "s3", "s4"], noticeItem)] });
  await act(async () => mounted.notify());
  await act(async () => mounted.notify());

  const group = screen.getByTestId("system-notice-group") as HTMLDetailsElement;
  expect(group.closest('[data-testid="transcript-row"]')?.getAttribute("data-row-id")).toBe("system-group:s1");
  // Nothing names s2, so no restore arms: the list falls to its end rather
  // than applying the captured offset to the new summary.
  expect(port.scrollTop).toBe(540);
  expect(port.querySelector<HTMLElement>('[data-view-anchor-id="s1"]')?.getBoundingClientRect().top).not.toBe(-20);
});

test("a collapsed intent group keeps the reader's summary when an older page prepends into its leader", async () => {
  const geometry = {
    width: 500,
    viewportHeight: 400,
    rowHeights: [640, 0],
    entryBoxes: {
      // readAnchorPositions measures a closed intent group by its summary.
      '[data-testid="intent-group"] > summary': { top: 100, height: 40 },
    },
  };
  const intentCall = (id: string, description: string): ItemModel => ({
    id,
    turnId: "turn_intent",
    type: "commandExecution",
    text: "",
    toolName: "read_file",
    description,
    status: "completed",
  });
  const turn = (items: ItemModel[]): TurnModel => ({ id: "turn_intent", status: "completed", items });
  const mounted = await mountReadingBodyTracked({
    geometry,
    turns: [turn([intentCall("tool_b", "Two")])],
    config: makeTranscriptDisplayConfig({
      kind: "custom",
      toolIntent: true,
      toolCalls: false,
      reasoning: false,
      expandByDefault: false,
      thinkingOpenByDefault: false,
    }),
    disclosureScope: "intent-summary-prepend",
    viewId: "intent-summary-prepend",
  });
  await act(async () => mounted.notify());
  const port = mounted.port();
  const readingSummary = () => screen.getByTestId("intent-group").querySelector<HTMLElement>(":scope > summary");
  await act(async () => {
    port.scrollTop = 120;
    fireEvent.scroll(port);
  });
  expect(readingSummary()?.getBoundingClientRect().top).toBe(-20);
  expect(captureTranscriptView("intent-summary-prepend")).toMatchObject({
    anchorId: "intent:tool_b",
    anchorOffset: -20,
  });
  expect((screen.getByTestId("intent-group") as HTMLDetailsElement).open).toBe(false);

  // The older page adds an action ahead of the group's leader, so the closed
  // summary moves to the new leader's id and keeps the old one as a member.
  mounted.rerender({ turns: [turn([intentCall("tool_a", "One"), intentCall("tool_b", "Two")])] });
  await act(async () => mounted.notify());
  await act(async () => mounted.notify());

  const grown = screen.getByTestId("intent-group") as HTMLDetailsElement;
  expect(grown.closest('[data-testid="transcript-row"]')?.getAttribute("data-row-id")).toBe(
    "intent-group:intent:tool_a",
  );
  expect(grown.open).toBe(false);
  expect(port.scrollTop).toBe(120);
  expect(readingSummary()?.getBoundingClientRect().top).toBe(-20);
});

// A width reflow must restore the call the reader is looking at, not the
// expanded run's summary above it. The run's static anchor is the only one the
// inventory knows, so the mounted member anchor has to win.
test("an expanded tool run restores the reading call through a width reflow", async () => {
  const geometry = {
    width: 500,
    viewportHeight: 400,
    rowHeights: [640, 0],
    entryBoxes: {
      '[data-view-anchor-id="a"]': { top: 0, height: 40 },
      '[data-view-anchor-id="b"]': { top: 40, height: 40 },
      '[data-view-anchor-id="c"]': { top: 80, height: 40 },
    },
  };
  const items = [toolItem("a", "read_file"), toolItem("b", "read_file"), toolItem("c", "glob")];
  const mounted = await mountReadingBodyTracked({
    geometry,
    turns: [{ id: "t1", status: "completed", items }],
    config: makeTranscriptDisplayConfig({ kind: "preset", level: "full" }),
    disclosureScope: "run-width-reflow",
    viewId: "run-width-reflow",
  });
  await act(async () => mounted.notify());
  const port = mounted.port();
  // Full renders the run open, so every member has its own mounted anchor.
  expect(port.querySelector('[data-view-anchor-id="c"]')).not.toBeNull();
  await act(async () => {
    port.scrollTop = 100;
    fireEvent.scroll(port);
  });
  const readingCall = () => port.querySelector<HTMLElement>('[data-view-anchor-id="c"]');
  expect(readingCall()?.getBoundingClientRect().top).toBe(-20);

  geometry.width = 352;
  geometry.rowHeights[0] = 700;
  geometry.entryBoxes['[data-view-anchor-id="c"]'] = { top: 80, height: 60 };
  await act(async () => mounted.notify());
  await waitFor(() => expect(port.scrollTop).toBe(120));
  expect(readingCall()?.getBoundingClientRect().top).toBe(-40);
});

// A live turn renders its completed calls as standalone rows, then folds them
// into one run row with a new virtual key when it settles. Nothing changes the
// viewport size, so the reflow path never runs; the reading call must still
// keep its place once the run mounts.
test("a live turn's coalesced run keeps the reading call where it was", async () => {
  const geometry: TranscriptTestGeometry = {
    width: 500,
    viewportHeight: 400,
    rowHeights: [300, 200, 200, 200, 1000, 0],
  };
  const opener = { id: "u", turnId: "t1", type: "userMessage", text: "look around", status: "completed" } as ItemModel;
  const items = [opener, toolItem("a", "read_file"), toolItem("b", "read_file"), toolItem("c", "read_file")];
  const tail = readingRow("tail");
  const liveTurns: ThreadModel["turns"] = [{ id: "t1", status: "inProgress", items }, tail];
  const settledTurns: ThreadModel["turns"] = [{ id: "t1", status: "completed", items }, tail];
  const mounted = await mountReadingBodyTracked({
    geometry,
    turns: liveTurns,
    config: makeTranscriptDisplayConfig({ kind: "preset", level: "full" }),
    disclosureScope: "live-fold",
    viewId: "live-fold",
  });
  await act(async () => mounted.notify());
  const port = mounted.port();
  await act(async () => {
    port.scrollTop = 720;
    fireEvent.scroll(port);
  });
  const readingCall = () => port.querySelector<HTMLElement>('[data-view-anchor-id="c"]');
  expect(readingCall()?.getBoundingClientRect().top).toBe(-20);

  geometry.rowHeights = [300, 700, 1000, 0];
  geometry.entryBoxes = {
    '[data-view-anchor-id="run:a"]': { top: 0, height: 700 },
    '[data-view-anchor-id="a"]': { top: 0, height: 200 },
    '[data-view-anchor-id="b"]': { top: 240, height: 200 },
    '[data-view-anchor-id="c"]': { top: 480, height: 200 },
  };
  mounted.rerender({ turns: settledTurns });
  await act(async () => mounted.notify());
  await act(async () => mounted.notify());
  await act(async () => mounted.notify());
  await waitFor(() => expect(port.scrollTop).toBe(800));
  expect(readingCall()?.getBoundingClientRect().top).toBe(-20);
});

// A live turn's thought starts as a standalone row, then joins its action
// group when the turn's first call arrives. The group row has a new virtual
// key, so the thought's reading point must still be restored.
test("a live thought joining its first action group keeps the reader's place", async () => {
  const geometry: TranscriptTestGeometry = {
    width: 500,
    viewportHeight: 400,
    rowHeights: [500, 0],
    entryBoxes: { '[data-view-anchor-id="thought_1"]': { top: 60, height: 200 } },
  };
  const thought = {
    id: "thought_1",
    turnId: "t1",
    type: "reasoning",
    text: "",
    status: "completed",
    reasoningSummaries: [["looking around"]],
  } as ItemModel;
  const call = toolItem("call_1", "read_file");
  const mounted = await mountReadingBodyTracked({
    geometry,
    turns: [{ id: "t1", status: "inProgress", items: [thought] }],
    config: makeTranscriptDisplayConfig({ kind: "preset", level: "intent" }),
    disclosureScope: "live-intent-regroup",
    viewId: "live-intent-regroup",
  });
  await act(async () => mounted.notify());
  const port = mounted.port();
  await act(async () => {
    port.scrollTop = 40;
    fireEvent.scroll(port);
  });
  const thoughtAnchor = () => port.querySelector<HTMLElement>('[data-view-anchor-id="thought_1"]');
  expect(thoughtAnchor()?.getBoundingClientRect().top).toBe(20);
  const thoughtSummary = thoughtAnchor()?.querySelector<HTMLElement>("summary");
  if (!thoughtSummary) throw new Error("the thought row rendered no focusable summary");
  thoughtSummary.focus();
  expect(document.activeElement).toBe(thoughtSummary);
  captureTranscriptView("live-intent-regroup");

  geometry.rowHeights = [600, 0];
  geometry.entryBoxes = {
    '[data-view-anchor-id="thought_1"]': { top: 120, height: 200 },
    '[data-view-anchor-id="intent:call_1"]': { top: 340, height: 120 },
  };
  mounted.rerender({ turns: [{ id: "t1", status: "inProgress", items: [thought, call] }] });
  await act(async () => mounted.notify());
  await act(async () => mounted.notify());
  await act(async () => mounted.notify());
  await waitFor(() => expect(port.scrollTop).toBe(100));
  expect(thoughtAnchor()?.getBoundingClientRect().top).toBe(20);
  await waitFor(() => expect(document.activeElement).toBe(thoughtAnchor()?.querySelector("summary")));
});

test.each([
  {
    name: "open group keeps focus on the moved thought summary",
    config: makeTranscriptDisplayConfig({ kind: "preset", level: "intent" }),
    folded: false,
  },
  {
    name: "folded group moves focus to its summary",
    config: makeTranscriptDisplayConfig({
      kind: "custom",
      toolIntent: true,
      toolCalls: false,
      reasoning: false,
      expandByDefault: false,
      thinkingOpenByDefault: false,
    }),
    folded: true,
  },
])("a live thought joining its first action group while following the live end: $name", async ({ config, folded }) => {
  const geometry: TranscriptTestGeometry = {
    width: 500,
    viewportHeight: 400,
    rowHeights: [500, 0],
    entryBoxes: { '[data-view-anchor-id="thought_1"]': { top: 60, height: 200 } },
  };
  const thought = {
    id: "thought_1",
    turnId: "t1",
    type: "reasoning",
    text: "",
    status: "completed",
    reasoningSummaries: [["looking around"]],
  } as ItemModel;
  const call = toolItem("call_1", "read_file");
  const mounted = await mountReadingBodyTracked({
    geometry,
    turns: [{ id: "t1", status: "inProgress", items: [thought] }],
    config,
    disclosureScope: "live-intent-regroup-bottom",
    viewId: "live-intent-regroup-bottom",
    followingBottom: () => true,
  });
  await act(async () => mounted.notify());
  const port = mounted.port();
  await act(async () => {
    port.scrollTop = Number.MAX_SAFE_INTEGER;
    fireEvent.scroll(port);
  });
  const thoughtAnchor = () => port.querySelector<HTMLElement>('[data-view-anchor-id="thought_1"]');
  const thoughtSummary = thoughtAnchor()?.querySelector<HTMLElement>("summary");
  if (!thoughtSummary) throw new Error("the thought row rendered no focusable summary");
  thoughtSummary.focus();
  expect(document.activeElement).toBe(thoughtSummary);

  geometry.rowHeights = [600, 0];
  geometry.entryBoxes = {
    '[data-view-anchor-id="thought_1"]': { top: 120, height: 200 },
    '[data-view-anchor-id="intent:call_1"]': { top: 340, height: 120 },
  };
  mounted.rerender({ turns: [{ id: "t1", status: "inProgress", items: [thought, call] }] });
  await act(async () => mounted.notify());
  await act(async () => mounted.notify());
  await act(async () => mounted.notify());
  await waitFor(() => expect(port.scrollTop + port.clientHeight).toBeGreaterThanOrEqual(port.scrollHeight - 1.5));
  const expectedFocus = folded
    ? screen.getByTestId("intent-group").querySelector<HTMLElement>(":scope > summary")
    : port.querySelector<HTMLElement>('[data-view-anchor-id="thought_1"] summary');
  await waitFor(() => expect(document.activeElement).toBe(expectedFocus));
});

test("a live turn's coalesced run keeps a following reader on the live end", async () => {
  const geometry = { width: 500, viewportHeight: 400, rowHeights: [300, 200, 200, 200, 1000, 0] };
  const opener = { id: "u", turnId: "t1", type: "userMessage", text: "look around", status: "completed" } as ItemModel;
  const items = [opener, toolItem("a", "read_file"), toolItem("b", "read_file"), toolItem("c", "read_file")];
  const tail = readingRow("tail");
  const liveTurns: ThreadModel["turns"] = [{ id: "t1", status: "inProgress", items }, tail];
  const settledTurns: ThreadModel["turns"] = [{ id: "t1", status: "completed", items }, tail];
  const mounted = await mountReadingBodyTracked({
    geometry,
    turns: liveTurns,
    config: makeTranscriptDisplayConfig({ kind: "preset", level: "full" }),
    disclosureScope: "live-fold-bottom",
    viewId: "live-fold-bottom",
  });
  await act(async () => mounted.notify());
  const port = mounted.port();
  await act(async () => {
    port.scrollTop = Number.MAX_SAFE_INTEGER;
    fireEvent.scroll(port);
  });
  expect(captureTranscriptView("live-fold-bottom")).toMatchObject({ followingBottom: true });

  geometry.rowHeights = [300, 700, 1000, 0];
  mounted.rerender({ turns: settledTurns });
  await act(async () => mounted.notify());
  await act(async () => mounted.notify());
  await act(async () => mounted.notify());
  await waitFor(() => expect(port.scrollTop + port.clientHeight).toBeGreaterThanOrEqual(port.scrollHeight - 1.5));
});

// A turn that folds into a closed run replaces the call's own row with a short
// summary. The call's captured offset is meaningless against that summary:
// landing the summary there scrolls it out of view and leaves the restore armed
// against the row it just scrolled past. The summary must land visible and the
// restore must complete.
test("a live turn's fold into a closed run lands the summary visible", async () => {
  const geometry = { width: 500, viewportHeight: 400, rowHeights: [300, 200, 200, 200, 1000, 0] };
  const opener = { id: "u", turnId: "t1", type: "userMessage", text: "look around", status: "completed" } as ItemModel;
  const items = [opener, toolItem("a", "read_file"), toolItem("b", "read_file"), toolItem("c", "read_file")];
  const tail = readingRow("tail");
  const liveTurns: ThreadModel["turns"] = [{ id: "t1", status: "inProgress", items }, tail];
  const settledTurns: ThreadModel["turns"] = [{ id: "t1", status: "completed", items }, tail];
  const mounted = await mountReadingBodyTracked({
    geometry,
    turns: liveTurns,
    config: makeTranscriptDisplayConfig({ kind: "preset", level: "full" }),
    disclosureScope: "closed-fold",
    viewId: "closed-fold",
  });
  await act(async () => mounted.notify());
  const port = mounted.port();
  await act(async () => {
    port.scrollTop = 800;
    fireEvent.scroll(port);
  });
  const readingCall = () => port.querySelector<HTMLElement>('[data-view-anchor-id="c"]');
  expect(readingCall()?.getBoundingClientRect().top).toBe(-100);

  // The settled calls fold into a run the reader keeps closed.
  setDisclosureOpen(scopedDisclosureId("closed-fold", "run:a"), false);
  geometry.rowHeights = [300, 40, 1000, 0];
  mounted.rerender({ turns: settledTurns });
  await act(async () => mounted.notify());
  await act(async () => mounted.notify());
  await act(async () => mounted.notify());
  const summary = port.querySelector<HTMLElement>('[data-view-anchor-id="run:a"]');
  await waitFor(() => expect(summary?.getBoundingClientRect().top).toBe(0));
  expect(port.scrollTop).toBe(300);
  // A completed restore captures the summary the reader now sees, not the
  // call it was reading when the run folded.
  expect(captureTranscriptView("closed-fold")).toMatchObject({ anchorId: "run:a", anchorOffset: 0 });
});

// A capture taken at a 400px-high, 152px-wide viewport, offset into an entry.
function readingCapture(anchorOffset: number, entryHeight = 1600): CapturedTranscriptView {
  return {
    anchorOffset,
    normalizedOffset: 0,
    followingBottom: false,
    readingPoint: { entryHeight, viewportHeight: 400, viewportWidth: 152 },
  };
}

test.each([
  { oldHeight: 1600, oldOffset: -900, nextHeight: 1000, want: -450 },
  { oldHeight: 1600, oldOffset: -900, nextHeight: 700, want: -225 },
  { oldHeight: 1600, oldOffset: -900, nextHeight: 300, want: 0 },
  // A short entry partly above the top keeps its 180px tail too.
  { oldHeight: 200, oldOffset: -20, nextHeight: 1000, want: -820 },
  { oldHeight: 1600, oldOffset: 30, nextHeight: 700, want: 30 },
  // An entry whose tail is showing keeps that tail where it was: a 1px tail
  // stays 1px rather than growing to fill the pane.
  { oldHeight: 1600, oldOffset: -1599, nextHeight: 2400, want: -2399 },
  { oldHeight: 1600, oldOffset: -1500, nextHeight: 1000, want: -900 },
  { oldHeight: 1600, oldOffset: -1500, nextHeight: 50, want: 0 },
])("width-only bounded reading point $oldOffset at $nextHeight", ({ oldHeight, oldOffset, nextHeight, want }) => {
  const captured = readingCapture(oldOffset, oldHeight);
  expect(readingPointOffset(captured, nextHeight, 400, 352)).toBe(want);
});

// A kept tail stays put when the viewport shrinks below it: the text at the
// viewport top doesn't move, and only content past the new fold is cut. Clamping
// the entry's bottom into the smaller viewport would move the reading line.
test("a kept tail stays in place when the viewport shrinks below it", () => {
  const captured = readingCapture(-1250);
  expect(readingPointOffset(captured, 1600, 300, 352)).toBe(-1250);
});

// A viewport-height-only change (composer-height settlement, say) doesn't
// reflow the entry, so the reading line stays where it was outright.
test.each([
  { label: "inside the entry", oldOffset: -900, nextViewport: 436 },
  { label: "inside the entry, shrinking", oldOffset: -900, nextViewport: 300 },
  { label: "at its start", oldOffset: 0, nextViewport: 436 },
  { label: "reading its tail", oldOffset: -1500, nextViewport: 436 },
])("a height-only change keeps the reading line, $label", ({ oldOffset, nextViewport }) => {
  const captured = readingCapture(oldOffset);
  expect(readingPointOffset(captured, 1600, nextViewport, 152)).toBe(oldOffset);
});

// An entry that shrank at the same width isn't a viewport change: the tail rule
// still bounds it, so it never lands wholly above the viewport.
test("an entry that shrinks at the same width keeps a real part visible", () => {
  const captured = readingCapture(-1500);
  expect(readingPointOffset(captured, 50, 436, 152)).toBe(0);
});

test("width-only policy preserves an ordinary display offset without a measured point", () => {
  expect(readingPointOffset({ anchorOffset: -900, normalizedOffset: 0, followingBottom: false }, 700, 400, 352)).toBe(
    -900,
  );
});

test.each([
  { label: "partial shrink", nextHeight: 700, nextViewport: 400, tailHeight: 1000, want: 225 },
  { label: "same-range unchanged rows", nextHeight: 1600, nextViewport: 500, tailHeight: 1000, want: 825 },
  { label: "equal-estimate overscan", nextHeight: 700, nextViewport: 400, tailHeight: 96, want: 225 },
  { label: "native scrollbar", nextHeight: 700, nextViewport: 400, tailHeight: 1000, scrollbarWidth: 15, want: 225 },
])(
  "width-only reflow preserves the current entry, $label",
  async ({ nextHeight, nextViewport, tailHeight, scrollbarWidth = 0, want }) => {
    const geometry = { width: 152, scrollbarWidth, viewportHeight: 400, rowHeights: [1600, tailHeight] };
    const row = (id: string): TurnModel => ({
      id,
      status: "completed",
      items: [{ id: `${id}-entry`, turnId: id, type: "userMessage", text: id, status: "completed" }],
    });
    const mounted = await mountReadingBodyTracked({
      geometry,
      turns: [row("current"), row("tail")],
      config: makeTranscriptDisplayConfig({ kind: "preset", level: "tools" }),
      disclosureScope: "width-only",
      viewId: "width-only",
    });
    const port = mounted.port();
    await act(async () => {
      mounted.notify();
      port.scrollTop = 1000;
      fireEvent.scroll(port);
    });
    await act(async () => {
      port.scrollTop = 900;
      fireEvent.scroll(port);
    });
    const entry = port.querySelector<HTMLElement>('[data-view-anchor-id="current-entry"]');
    if (!entry) throw new Error("Real TranscriptBody has no current entry");
    expect(entry.getBoundingClientRect().top - port.getBoundingClientRect().top).toBe(-900);
    geometry.width = 352;
    geometry.viewportHeight = nextViewport;
    geometry.rowHeights = [nextHeight, tailHeight];
    await act(async () => mounted.notify());
    await waitFor(() => expect(port.scrollTop).toBe(want));
    await waitFor(() =>
      expect(captureTranscriptView("width-only")).toMatchObject({ anchorId: "current-entry", anchorOffset: -want }),
    );
    expect(
      port.querySelector('[data-view-anchor-id="current-entry"] [data-testid="user-bubble"]')?.textContent?.trim(),
    ).toBe("current");
  },
);

function readingRow(id: string): TurnModel {
  return {
    id,
    status: "completed",
    items: [{ id: `${id}-entry`, turnId: id, type: "userMessage", text: id, status: "completed" }],
  };
}

test.each([
  // The later change is height-only, so the reading line stays where it was.
  { start: 900, intermediate: 225, want: 225 },
  // Scrolled into the entry's last 350px: that tail stays where it was.
  { start: 1250, intermediate: 350, want: 350 },
])(
  "width reflow retains the reading point through a later viewport resize at $start",
  async ({ start, intermediate, want }) => {
    const geometry = { width: 152, viewportHeight: 400, rowHeights: [1600, 1000] };
    const mounted = await mountReadingBodyTracked({
      geometry,
      turns: [readingRow("current"), readingRow("tail")],
      config: makeTranscriptDisplayConfig({ kind: "preset", level: "tools" }),
      disclosureScope: "viewport-reading",
      viewId: "viewport-reading",
    });
    const port = mounted.port();
    await act(async () => {
      mounted.notify();
      port.scrollTop = start + 100;
      fireEvent.scroll(port);
    });
    await act(async () => {
      port.scrollTop = start;
      fireEvent.scroll(port);
    });
    geometry.width = 352;
    geometry.rowHeights[0] = 700;
    await act(async () => mounted.notify());
    expect(port.scrollTop).toBe(intermediate);
    // The reflow completes on its landing's scroll event, a frame before the resize.
    await waitFor(() =>
      expect(captureTranscriptView("viewport-reading")).toMatchObject({ anchorOffset: -intermediate }),
    );
    geometry.viewportHeight = 436;
    await act(async () => mounted.notify((target) => target === port));
    expect(port.scrollTop).toBe(want);
    expect(captureTranscriptView("viewport-reading")).toMatchObject({
      anchorId: "current-entry",
      anchorOffset: -want,
      followingBottom: false,
    });
    expect(
      port.querySelector('[data-view-anchor-id="current-entry"] [data-testid="user-bubble"]')?.textContent?.trim(),
    ).toBe("current");
  },
);

// The 275 -> 240 shrink keeps the reading line where it was. Once observed, the
// 240px viewport is the committed geometry the later width reflow measures
// progress against: the reader is 12578px into a usable depth of 12853.14 - 240,
// and the same fraction of the new depth (7036.17 - 480) is 6537.9. Unobserved,
// the reflow still measures against 275 and lands at 6556.1.
test.each([
  { settled: false, reflowed: 6556.098576275061 },
  { settled: true, reflowed: 6537.9061643301075 },
])("viewport shrink retains committed reading progress, observed=$settled", async ({ settled, reflowed }) => {
  const selector = '[data-view-anchor-id="current-entry"]';
  const geometry = {
    width: 152,
    scrollbarWidth: 15,
    viewportHeight: 275,
    rowHeights: [12974.03125, 1000],
    entryBoxes: { [selector]: { top: 0, height: 12853.140625 } },
  };
  const listRef = createRef<VirtualListHandle>();
  const mounted = await mountReadingBodyTracked({
    geometry,
    turns: [readingRow("current"), readingRow("tail")],
    config: makeTranscriptDisplayConfig({ kind: "preset", level: "tools" }),
    disclosureScope: "return-viewport-snapshot",
    viewId: "return-viewport-snapshot",
    listRef,
  });
  const port = mounted.port();
  await act(async () => {
    mounted.notify();
    port.scrollTop = 12678;
    fireEvent.scroll(port);
  });
  await act(async () => {
    port.scrollTop = 12578;
    fireEvent.scroll(port);
  });
  expect(captureTranscriptView("return-viewport-snapshot")).toMatchObject({
    anchorOffset: -12578,
    readingPoint: { viewportHeight: 275, entryHeight: 12853.140625 },
  });
  geometry.viewportHeight = 240;
  if (settled) await act(async () => mounted.notify((target) => target === port));
  expect(listRef.current?.isLayoutCurrent()).toBe(settled);
  expect(port.clientHeight).toBe(240);
  expect(captureTranscriptView("return-viewport-snapshot")?.readingPoint?.viewportHeight).toBe(settled ? 240 : 275);
  expect(port.scrollTop).toBe(12578);
  geometry.width = 352;
  geometry.viewportHeight = 480;
  geometry.rowHeights[0] = 7065.484375;
  geometry.entryBoxes[selector].height = 7036.171875;
  await act(async () => mounted.notify());
  expect(Math.abs(port.scrollTop - reflowed)).toBeLessThanOrEqual(2);
  // The reflow completes on its landing's scroll event, a frame before the resize.
  await waitFor(() =>
    expect(captureTranscriptView("return-viewport-snapshot")?.readingPoint?.viewportHeight).toBe(480),
  );
  geometry.viewportHeight = 516;
  await act(async () => mounted.notify((target) => target === port));
  expect(Math.abs(port.scrollTop - reflowed)).toBeLessThanOrEqual(2);
  expect(port.querySelector(`${selector} [data-testid="user-bubble"]`)?.textContent?.trim()).toBe("current");
});

test("width-only reflow preserves useful content beside a Chat-filtered daemon steer", async () => {
  // The Chat-filtered turn renders no row at all, and the end inset is last.
  const geometry = { width: 152, viewportHeight: 400, rowHeights: [1600, 1000, 0] };
  const mounted = await mountReadingBodyTracked({
    geometry,
    turns: [
      readingRow("current"),
      {
        id: "filtered",
        status: "completed",
        items: [
          {
            id: "filtered-steer",
            turnId: "filtered",
            type: "steering",
            source: "daemon",
            text: "Internal steering",
            status: "completed",
          },
        ],
      },
      readingRow("tail"),
    ],
    config: makeTranscriptDisplayConfig({ kind: "preset", level: "chat" }),
    disclosureScope: "filtered-reading",
    viewId: "filtered-reading",
  });
  const port = mounted.port();
  await startReading(port, mounted.notify);
  expect(port.querySelector('[data-row-id="turn-footer:filtered"]')).toBeNull();
  expect(port.querySelector('[data-view-anchor-id="filtered-steer"]')).toBeNull();
  expect(port.scrollTop).toBe(900);
  geometry.width = 352;
  geometry.rowHeights = [700, 1000, 0];
  await act(async () => mounted.notify());
  await waitFor(() => expect(port.scrollTop).toBe(225));
  await waitFor(() =>
    expect(captureTranscriptView("filtered-reading")).toMatchObject({
      anchorId: "current-entry",
      anchorOffset: -225,
    }),
  );
  expect(
    port.querySelector('[data-view-anchor-id="current-entry"] [data-testid="user-bubble"]')?.textContent?.trim(),
  ).toBe("current");
});

test("width-only reflow preserves the first visible row beside a fractional predecessor", async () => {
  // The reading row itself measures 29.3125, so the reader's line rests on a
  // fractional offset that a reflow above it must not disturb.
  const geometry = { width: 777, viewportHeight: 400, rowHeights: [4156.484375, 29.3125, 4156.484375, 0] };
  const mounted = await mountReadingBodyTracked({
    geometry,
    turns: [readingRow("older"), readingRow("current"), readingRow("tail")],
    config: makeTranscriptDisplayConfig({ kind: "preset", level: "tools" }),
    disclosureScope: "fractional-reading",
    viewId: "fractional-reading",
  });
  const port = mounted.port();
  const entry = port.querySelector<HTMLElement>('[data-view-anchor-id="current-entry"]');
  if (!entry) throw new Error("Real fractional reader has no current entry");
  const firstVisibleRow = () => {
    const bounds = port.getBoundingClientRect();
    return [...port.querySelectorAll<HTMLElement>("[data-row-id]")].find((node) => {
      const box = node.getBoundingClientRect();
      return box.bottom > bounds.top && box.top < bounds.bottom;
    })?.dataset.rowId;
  };
  await act(async () => {
    mounted.notify();
    port.scrollTop += entry.getBoundingClientRect().top + 28;
    fireEvent.scroll(port);
  });
  expect(firstVisibleRow()).toBe("current-entry");
  const before = captureTranscriptView("fractional-reading");
  expect(before).toMatchObject({ anchorId: "current-entry" });
  geometry.width = 364;
  geometry.rowHeights = [7036.171875, 29.3125, 7036.171875, 0];
  await act(async () => mounted.notify());
  await waitFor(() => expect(firstVisibleRow()).toBe("current-entry"));
  // The reading row keeps its fractional height, so the reading offset is
  // unchanged too.
  expect(captureTranscriptView("fractional-reading")).toMatchObject({
    anchorId: "current-entry",
    anchorOffset: before?.anchorOffset,
  });
  expect(entry.querySelector('[data-testid="user-bubble"]')?.textContent?.trim()).toBe("current");
});

async function startReading(port: HTMLElement, notify: () => void): Promise<void> {
  await act(async () => {
    notify();
    port.scrollTop = 1000;
    fireEvent.scroll(port);
  });
  await act(async () => {
    port.scrollTop = 900;
    fireEvent.scroll(port);
  });
  expect(port.querySelector('[data-view-anchor-id="current-entry"]')?.getBoundingClientRect().top).toBe(-900);
}

test("width-only reflow keeps end following without restoring stale entry focus", async () => {
  const geometry = { width: 152, viewportHeight: 400, rowHeights: [1600, 1000, 0] };
  const mounted = await mountReadingBodyTracked({
    geometry,
    turns: [readingRow("current"), readingRow("tail")],
    config: makeTranscriptDisplayConfig({ kind: "preset", level: "tools" }),
    disclosureScope: "following-reflow",
    viewId: "following-reflow",
    before: <button type="button">Outside follower</button>,
  });
  const port = mounted.port();
  await act(async () => {
    mounted.notify();
    port.scrollTop = 2200;
    fireEvent.scroll(port);
  });
  const tail = port.querySelector<HTMLElement>('[data-view-anchor-id="tail-entry"]');
  if (!tail) throw new Error("Real end follower has no tail entry");
  tail.tabIndex = -1;
  tail.focus();
  await act(async () => fireEvent.scroll(port));
  expect(tail.getBoundingClientRect().top).toBe(-600);
  const outside = screen.getByRole("button", { name: "Outside follower" });
  outside.focus();
  geometry.width = 352;
  geometry.rowHeights = [700, 1000, 0];
  await act(async () => mounted.notify());
  await waitFor(() => expect(port.scrollTop).toBe(1300));
  expect(document.activeElement).toBe(outside);
  expect(captureTranscriptView("following-reflow")).toMatchObject({
    anchorId: "tail-entry",
    anchorOffset: -600,
    followingBottom: true,
    readingPoint: { viewportWidth: 352 },
  });
});

test.each(["zero width", "zero viewport", "zero row", "repeated widths"])(
  "width-only reflow waits through $0 before measured recovery",
  async (scene) => {
    const geometry = { width: 152, viewportHeight: 400, rowHeights: [1600, 1000] };
    const mounted = await mountReadingBodyTracked({
      geometry,
      turns: [readingRow("current"), readingRow("tail")],
      config: makeTranscriptDisplayConfig({ kind: "preset", level: "tools" }),
      disclosureScope: "recover",
      viewId: "recover",
    });
    const port = mounted.port();
    await startReading(port, mounted.notify);
    geometry.width = scene === "zero width" ? 0 : 252;
    geometry.viewportHeight = scene === "zero viewport" ? 0 : 400;
    geometry.rowHeights = [scene === "zero width" ? 1600 : scene === "zero row" ? 0 : 700, 1000];
    await act(async () => mounted.notify((target) => scene !== "repeated widths" || target === port));
    expect(captureTranscriptView("recover")).toMatchObject({ anchorId: "current-entry", anchorOffset: -900 });
    geometry.width = 352;
    geometry.viewportHeight = scene === "zero width" ? 500 : 400;
    geometry.rowHeights = [scene === "zero width" ? 1600 : scene === "repeated widths" ? 1000 : 700, 1000];
    await notifyWithNewRows(mounted);
    const want = scene === "zero width" ? 825 : scene === "repeated widths" ? 450 : 225;
    await waitFor(() => expect(port.scrollTop).toBe(want));
    await waitFor(() =>
      expect(captureTranscriptView("recover")).toMatchObject({ anchorId: "current-entry", anchorOffset: -want }),
    );
    expect(
      port.querySelector('[data-view-anchor-id="current-entry"] [data-testid="user-bubble"]')?.textContent?.trim(),
    ).toBe("current");
  },
);

test("width-only reflow retains the pre-arm capture when the real read view becomes unreadable", async () => {
  const geometry = { width: 152, viewportHeight: 400, rowHeights: [1600, 1000] };
  const lifetime = conversationPaneLifetime({
    id: "pre-arm-pane",
    type: "transcript",
    params: { ref: "preview:pre-arm" },
    slot: "secondary",
  });
  const view = retainedTranscriptReadView(lifetime, "preview:pre-arm", "transcript");
  const config = makeTranscriptDisplayConfig({ kind: "preset", level: "tools" });
  view.setReadable(true);
  const mounted = await mountReadingBodyTracked({
    geometry,
    turns: [readingRow("current"), readingRow("tail")],
    config,
    disclosureScope: view.id,
    viewId: view.id,
  });
  try {
    const port = mounted.port();
    const focused = port.querySelector<HTMLElement>('[data-view-anchor-id="current-entry"]');
    if (!focused) throw new Error("Retained reader has no source anchor");
    focused.tabIndex = -1;
    focused.focus();
    await startReading(port, mounted.notify);
    geometry.width = 352;
    geometry.rowHeights = [700, 1000];
    view.setReadable(false);
    const transferred = view.getCapture();
    expect(transferred).toMatchObject({
      anchorId: "current-entry",
      anchorOffset: -900,
      focusedEntryId: "current-entry",
    });
    mounted.unmount();
    view.setReadable(true);
    await mounted.mount({ initialViewCapture: transferred });
    const returnedPort = mounted.port();
    await act(async () => mounted.notify());
    await waitFor(() => expect(returnedPort.scrollTop).toBe(225));
    expect(view.getCapture()).toBe(transferred);
    await waitFor(() =>
      expect(captureTranscriptView(view.id)).toMatchObject({ anchorId: "current-entry", anchorOffset: -225 }),
    );
  } finally {
    lifetime.dispose();
  }
});

test("width-only reflow transfers the original point through real display capture-before-publication", async () => {
  resetTranscriptDisplayStoreForTests();
  const tools = makeTranscriptDisplayConfig({ kind: "preset", level: "tools" });
  transcriptDisplayStore.getState().setLocal("desktop", tools);
  const geometry = { width: 152, viewportHeight: 400, rowHeights: [1600, 1000] };
  function useDisplayConfig() {
    return useStore(transcriptDisplayStore, (state) => state.local.desktop ?? tools);
  }
  const mounted = await mountReadingBodyTracked({
    geometry,
    turns: [readingRow("current"), readingRow("tail")],
    config: useDisplayConfig,
    disclosureScope: "display-reflow",
    viewId: "display-reflow",
  });
  let unsubscribe: (() => void) | undefined;
  try {
    const port = mounted.port();
    await startReading(port, mounted.notify);
    geometry.width = 352;
    geometry.rowHeights = [700, 1000];
    let publishedCapture: ReturnType<typeof captureTranscriptView>;
    unsubscribe = transcriptDisplayStore.subscribe(() => {
      publishedCapture = captureTranscriptView("display-reflow");
    });
    await act(async () =>
      transcriptDisplayStore
        .getState()
        .setLocal("desktop", makeTranscriptDisplayConfig({ kind: "preset", level: "chat" })),
    );
    expect(publishedCapture).toMatchObject({ anchorId: "current-entry", anchorOffset: -900 });
    await act(async () => mounted.notify());
    await waitFor(() => expect(port.scrollTop).toBe(225));
    await waitFor(() =>
      expect(captureTranscriptView("display-reflow")).toMatchObject({ anchorId: "current-entry", anchorOffset: -225 }),
    );
  } finally {
    unsubscribe?.();
    // The display store reset updates the mounted body, so dispose it first.
    mounted.dispose();
    resetTranscriptDisplayStoreForTests();
  }
});

test("width-only reflow applies a real 300px prepend once", async () => {
  const geometry = { width: 152, viewportHeight: 400, rowHeights: [1600, 1000, 0] };
  const turns = [readingRow("current"), readingRow("tail")];
  const mounted = await mountReadingBodyTracked({
    geometry,
    turns,
    config: makeTranscriptDisplayConfig({ kind: "preset", level: "tools" }),
    disclosureScope: "reflow-prepend",
    viewId: "reflow-prepend",
  });
  const port = mounted.port();
  await startReading(port, mounted.notify);
  geometry.width = 352;
  geometry.rowHeights = [300, 1000, 1000, 0];
  await act(async () => mounted.rerender({ turns: [readingRow("older"), ...turns] }));
  await act(async () => mounted.notify());
  await waitFor(() => expect(port.scrollTop).toBe(750));
  await waitFor(() =>
    expect(captureTranscriptView("reflow-prepend")).toMatchObject({ anchorId: "current-entry", anchorOffset: -450 }),
  );
  expect(
    port.querySelector('[data-view-anchor-id="current-entry"] [data-testid="user-bubble"]')?.textContent?.trim(),
  ).toBe("current");
});

test("width-only reflow retains original intent through a real clamp and later relevant measurement", async () => {
  const geometry = { width: 152, viewportHeight: 400, rowHeights: [1600, 96] };
  const mounted = await mountReadingBodyTracked({
    geometry,
    turns: [readingRow("current"), readingRow("tail")],
    config: makeTranscriptDisplayConfig({ kind: "preset", level: "tools" }),
    disclosureScope: "clamp-reflow",
    viewId: "clamp-reflow",
  });
  const port = mounted.port();
  await startReading(port, mounted.notify);
  geometry.width = 352;
  geometry.rowHeights = [700, 48];
  await act(async () => mounted.notify((target) => target === port || target.dataset.index === "0"));
  expect(port.scrollTop).toBeLessThan(900);
  expect(port.querySelector('[data-index="1"]')?.getBoundingClientRect().height).toBe(48);
  expect(captureTranscriptView("clamp-reflow")).toMatchObject({
    anchorId: "current-entry",
    anchorOffset: -900,
    followingBottom: false,
  });
  geometry.rowHeights = [700, 96];
  await act(async () => mounted.notify());
  await waitFor(() => expect(port.scrollTop).toBe(225));
  await waitFor(() =>
    expect(captureTranscriptView("clamp-reflow")).toMatchObject({
      anchorId: "current-entry",
      anchorOffset: -225,
      followingBottom: false,
    }),
  );
});

test("width-only reflow mounts its known source after shrink removes it from the rendered range", async () => {
  const geometry = { width: 152, viewportHeight: 400, rowHeights: [1600, ...Array.from({ length: 20 }, () => 96)] };
  const frames = holdReaderFrames();
  const mounted = await mountReadingBodyTracked({
    geometry,
    turns: [readingRow("current"), ...Array.from({ length: 20 }, (_, index) => readingRow(`tail-${index}`))],
    config: makeTranscriptDisplayConfig({ kind: "preset", level: "tools" }),
    disclosureScope: "outside-reflow",
    viewId: "outside-reflow",
  });
  try {
    const port = mounted.port();
    await startReading(port, mounted.notify);
    geometry.width = 352;
    geometry.rowHeights[0] = 100;
    await act(async () => mounted.notify());
    // The next observer delivery measures newly mounted overscan, including equal estimates.
    await notifyWithNewRows(mounted, frames);
    await waitFor(() => expect(port.scrollTop).toBe(0));
    await waitFor(() =>
      expect(captureTranscriptView("outside-reflow")).toMatchObject({ anchorId: "current-entry", anchorOffset: 0 }),
    );
    expect(
      port.querySelector('[data-view-anchor-id="current-entry"] [data-testid="user-bubble"]')?.textContent?.trim(),
    ).toBe("current");
  } finally {
    frames.restore();
  }
});

test.each([
  { level: "tools", order: "old width" },
  { level: "tools", order: "new width" },
  { level: "intent", order: "old width" },
  { level: "intent", order: "new width" },
] as const)(
  "width-only reflow aligns a closed $level alias in $order observer order without opening or focusing it",
  async ({ level, order }) => {
    const geometry = {
      width: 152,
      viewportHeight: 400,
      rowHeights: [1600, 2000, 100],
      entryBoxes: { summary: { top: 0, height: 40 } },
    };
    const mounted = await mountReadingBodyTracked({
      geometry,
      turns: [
        {
          id: "t1",
          status: "completed",
          items: [toolItem("a", "read_file"), toolItem("b", "read_file"), toolItem("c", "glob")],
        },
        readingRow("tail"),
      ],
      config: makeTranscriptDisplayConfig({ kind: "preset", level: "full" }),
      disclosureScope: "alias-reflow",
      viewId: "alias-reflow",
      before: <button type="button">Outside reader</button>,
    });
    const port = mounted.port();
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
    await act(async () => {
      mounted.notify();
      port.scrollTop = 1000;
      fireEvent.scroll(port);
    });
    await act(async () => {
      port.scrollTop = 900;
      fireEvent.scroll(port);
    });
    expect(port.querySelector('[data-view-anchor-id="run:a"]')?.getBoundingClientRect().top).toBe(-900);
    const outside = screen.getByRole("button", { name: "Outside reader" });
    outside.focus();
    // A browser delivers earlier scroll steps before the mode switch changes
    // the row set. Flush them while the full rows are still mounted so the
    // scroll listener captures the run:a reading point instead of falling
    // back among the collapsed alias rows at the old width.
    await act(async () => mounted.notify(() => false));
    // Switching display levels publishes through the real view transition,
    // which holds the pre-switch reading point while the closed alias rows
    // measure at the old width, then resolves it on the width reflow.
    let openAfterClick: boolean | undefined;
    transitionTranscriptViews(() => {
      mounted.rerender({ config: makeTranscriptDisplayConfig({ kind: "preset", level }) });
      {
        const summary = port.querySelector('details[data-testid="intent-group"] > summary');
        if (!summary) throw new Error("Intent alias has no real summary");
        fireEvent.click(summary);
        openAfterClick = summary.parentElement?.hasAttribute("open");
      }
    }, `Transcript display ${level}`);
    expect(openAfterClick).toBe(false);
    // The mode switch mounts its new rows first: their observer registrations
    // attach in a microtask, which a browser finishes before it delivers the
    // next observation. Flush that before the reflow arrives.
    await act(async () => {});
    await act(async () => {
      vi.advanceTimersByTime(150);
    });
    vi.useRealTimers();
    if (order === "old width") {
      // A browser can deliver the closed row's resize at the old width before
      // the width reflow follows.
      geometry.rowHeights = [80, 2000, 100];
      await act(async () => mounted.notify());
      geometry.width = 352;
      await act(async () => mounted.notify());
    } else {
      // Or it delivers the width reflow and the closed row's resize together.
      geometry.width = 352;
      geometry.rowHeights = [80, 2000, 100];
      await act(async () => mounted.notify());
    }
    await waitFor(() => expect(port.scrollTop).toBe(0));
    const closed = port.querySelector<HTMLDetailsElement>('details[data-testid="intent-group"]');
    expect(closed?.open).toBe(false);
    expect(closed?.querySelector("summary")?.getBoundingClientRect().top).toBe(0);
    expect(closed?.querySelector("summary")?.getBoundingClientRect().height).toBe(40);
    expect(document.activeElement).toBe(outside);
    // The restore completes on its landing's scroll event, a frame after it lands.
    await waitFor(() =>
      expect(captureTranscriptView("alias-reflow")?.anchorId).toBe(level === "tools" ? "a" : "intent:a"),
    );
  },
);

test.each([
  { intoRun: 10, intoGroup: 10 },
  { intoRun: 25, intoGroup: 0 },
])(
  "Chat keeps a closed run visible when the reader is $intoRun pixels into its summary",
  async ({ intoRun, intoGroup }) => {
    const geometry = {
      width: 1100,
      viewportHeight: 400,
      rowHeights: [100, 30, 2000, 100],
      entryBoxes: {
        '[data-testid="tool-run"] > summary': { top: 0, height: 26 },
        '[data-testid="intent-group"] > summary': { top: 0, height: 25 },
      },
    };
    const mounted = await mountReadingBodyTracked({
      geometry,
      turns: [
        {
          id: "t1",
          status: "completed",
          items: [
            toolItem("lead", "use_skill"),
            toolItem("a", "read_file"),
            toolItem("b", "read_file"),
            toolItem("c", "glob"),
          ],
        },
        readingRow("tail"),
      ],
      config: makeTranscriptDisplayConfig({
        kind: "custom",
        toolIntent: true,
        toolCalls: true,
        reasoning: false,
        expandByDefault: false,
        thinkingOpenByDefault: false,
      }),
      disclosureScope: "summary-change",
      viewId: "summary-change",
    });
    const port = mounted.port();
    await act(async () => {
      mounted.notify();
      port.scrollTop = 200;
      fireEvent.scroll(port);
    });
    await act(async () => {
      port.scrollTop = 100 + intoRun;
      fireEvent.scroll(port);
    });
    await act(async () => mounted.notify(() => false));
    expect(captureTranscriptView("summary-change")).toMatchObject({
      anchorId: "run:a",
      anchorOffset: -intoRun,
      followingBottom: false,
    });
    transitionTranscriptViews(() => {
      mounted.rerender({ config: makeTranscriptDisplayConfig({ kind: "preset", level: "chat" }) });
    }, "Transcript display chat");
    await act(async () => {});
    geometry.rowHeights = [30, 2000, 100];
    await act(async () => mounted.notify());
    expect(port.querySelector<HTMLDetailsElement>('[data-view-anchor-id="intent:lead"] > details')?.open).toBe(false);
    await waitFor(() => expect(port.scrollTop).toBe(intoGroup));
    await waitFor(() =>
      expect(captureTranscriptView("summary-change")).toMatchObject({
        anchorId: "intent:lead",
        anchorOffset: 0 - intoGroup,
      }),
    );
  },
);

test("a display change that keeps an expanded run open clears the restore", async () => {
  const geometry = {
    width: 152,
    viewportHeight: 400,
    rowHeights: [1600, 2000, 100],
    entryBoxes: { summary: { top: 0, height: 40 } },
  };
  const mounted = await mountReadingBodyTracked({
    geometry,
    turns: [
      {
        id: "t1",
        status: "completed",
        items: [toolItem("a", "read_file"), toolItem("b", "read_file"), toolItem("c", "glob")],
      },
      readingRow("tail"),
    ],
    config: makeTranscriptDisplayConfig({ kind: "preset", level: "full" }),
    disclosureScope: "open-change",
    viewId: "open-change",
  });
  const port = mounted.port();
  await act(async () => {
    mounted.notify();
    port.scrollTop = 1000;
    fireEvent.scroll(port);
  });
  await act(async () => {
    port.scrollTop = 900;
    fireEvent.scroll(port);
  });
  await act(async () => mounted.notify(() => false));
  expect(captureTranscriptView("open-change")).toMatchObject({ anchorId: "run:a", anchorOffset: -900 });

  // Publish and arm the restore in one React update, before the new layout commits.
  await act(async () => {
    transitionTranscriptViews(() => {
      mounted.rerender({ config: makeTranscriptDisplayConfig({ kind: "preset", level: "tools" }) });
    }, "Transcript display tools");
  });
  await act(async () => mounted.notify());
  expect(port.querySelector<HTMLDetailsElement>('details[data-testid="intent-group"]')?.open).toBe(true);
  expect(port.scrollTop).toBe(900);
  await act(async () => {
    port.scrollTop = 1200;
    fireEvent.scroll(port);
  });
  expect(captureTranscriptView("open-change")).toMatchObject({ anchorId: "a", anchorOffset: -1200 });
});

test.each(["tools", "chat"] as const)("display store reveals the %s summary before reflow", async (level) => {
  resetTranscriptDisplayStoreForTests();
  const full = makeTranscriptDisplayConfig({ kind: "preset", level: "full" });
  const target = makeTranscriptDisplayConfig({ kind: "preset", level });
  const anchorId = level === "tools" ? "a" : "intent:a";
  transcriptDisplayStore.getState().setLocal("desktop", full);
  function useDisplayConfig() {
    return useStore(transcriptDisplayStore, (state) => state.local.desktop ?? full);
  }
  const geometry = {
    width: 152,
    viewportHeight: 400,
    rowHeights: [1600, 2000, 100],
    entryBoxes: { summary: { top: 0, height: 40 } },
  };
  const mounted = await mountReadingBodyTracked({
    geometry,
    turns: [
      {
        id: "t1",
        status: "completed",
        items: [toolItem("a", "read_file"), toolItem("b", "read_file"), toolItem("c", "glob")],
      },
      readingRow("tail"),
    ],
    config: useDisplayConfig,
    disclosureScope: "store-reflow",
    viewId: "store-reflow",
  });
  try {
    const port = mounted.port();
    await act(async () => {
      mounted.notify();
      port.scrollTop = 1000;
      fireEvent.scroll(port);
    });
    await act(async () => {
      port.scrollTop = 900;
      fireEvent.scroll(port);
    });
    expect(captureTranscriptView("store-reflow")).toMatchObject({ anchorId: "run:a", anchorOffset: -900 });
    await act(async () => {
      if (level === "tools") setDisclosureOpen(scopedDisclosureId("store-reflow", "intent-group:a"), false);
      transcriptDisplayStore.getState().setLocal("desktop", target);
    });
    geometry.rowHeights = [80, 2000, 100];
    await act(async () => mounted.notify());
    const closed = port.querySelector<HTMLDetailsElement>(`[data-view-anchor-id="${anchorId}"] > details`);
    expect(closed?.open).toBe(false);
    await waitFor(() => expect(port.scrollTop).toBe(0));
    expect(closed?.querySelector("summary")?.getBoundingClientRect().top).toBe(0);
    await waitFor(() => expect(captureTranscriptView("store-reflow")).toMatchObject({ anchorId, anchorOffset: 0 }));
    geometry.width = 352;
    await act(async () => mounted.notify());
    await act(async () => mounted.notify());
    await waitFor(() => expect(port.scrollTop).toBe(0));
    await waitFor(() => expect(captureTranscriptView("store-reflow")).toMatchObject({ anchorId, anchorOffset: 0 }));
    await act(async () => {
      port.scrollTop = 900;
      fireEvent.scroll(port);
    });
    await act(async () => mounted.notify());
    expect(port.scrollTop).toBe(900);
    await waitFor(() =>
      expect(captureTranscriptView("store-reflow")).toMatchObject({ anchorId: "tail-entry", anchorOffset: -820 }),
    );
  } finally {
    mounted.dispose();
    resetTranscriptDisplayStoreForTests();
  }
});

test.each([
  { earlierHeight: 200, want: 0, wantOffset: 0 },
  { earlierHeight: 1000, want: 600, wantOffset: -600 },
])(
  "width-only reflow uses the equally near earlier message at $earlierHeight when its source is removed",
  async ({ earlierHeight, want, wantOffset }) => {
    const geometry = { width: 152, viewportHeight: 400, rowHeights: [200, 1600, 200, 1000, 0] };
    const mounted = await mountReadingBodyTracked({
      geometry,
      turns: [
        readingRow("earlier"),
        { id: "t1", status: "completed", items: [toolItem("removed", "read_file")] },
        readingRow("later"),
        readingRow("tail"),
      ],
      config: makeTranscriptDisplayConfig({ kind: "preset", level: "tools" }),
      disclosureScope: "removed-reflow",
      viewId: "removed-reflow",
    });
    const port = mounted.port();
    await act(async () => {
      mounted.notify();
      port.scrollTop = 1200;
      fireEvent.scroll(port);
    });
    await act(async () => {
      port.scrollTop = 1100;
      fireEvent.scroll(port);
    });
    expect(port.querySelector('[data-view-anchor-id="removed"]')?.getBoundingClientRect().top).toBe(-900);
    // The hidden source turn renders no row at all.
    geometry.width = 352;
    geometry.rowHeights = [earlierHeight, 200, 1000, 0];
    mounted.rerender({
      config: makeTranscriptDisplayConfig({
        kind: "custom",
        toolIntent: false,
        toolCalls: false,
        reasoning: false,
        expandByDefault: false,
        thinkingOpenByDefault: false,
      }),
    });
    expect(port.querySelector('[data-view-anchor-id="intent:removed"]')).toBeNull();
    await act(async () => mounted.notify());
    await waitFor(() => expect(port.scrollTop).toBe(want));
    await waitFor(() =>
      expect(captureTranscriptView("removed-reflow")).toMatchObject({
        anchorId: "earlier-entry",
        anchorOffset: wantOffset,
      }),
    );
    expect(port.querySelector('[data-view-anchor-id="removed"]')).toBeNull();
    expect(
      port.querySelector('[data-view-anchor-id="earlier-entry"] [data-testid="user-bubble"]')?.textContent?.trim(),
    ).toBe("earlier");
  },
);

test.each([
  { height: 400, want: 0, wantOffset: 0, followingBottom: true },
  { height: 1500, want: 450, wantOffset: -450, followingBottom: false },
])(
  "width-only reflow uses normalized fallback with no semantic entry at $height",
  async ({ height, want, wantOffset, followingBottom }) => {
    const geometry = { width: 152, viewportHeight: 400, rowHeights: [1600, 1000] };
    const mounted = await mountReadingBodyTracked({
      geometry,
      turns: [readingRow("current"), readingRow("tail")],
      config: makeTranscriptDisplayConfig({ kind: "preset", level: "tools" }),
      disclosureScope: "normalized-reflow",
      viewId: "normalized-reflow",
    });
    const port = mounted.port();
    await startReading(port, mounted.notify);
    geometry.width = 352;
    geometry.rowHeights = [height];
    await act(async () =>
      mounted.rerender({
        turns: [],
        trailingRow: {
          id: "remaining-content",
          content: <div data-testid="remaining-content">Remaining content</div>,
        },
      }),
    );
    await act(async () => mounted.notify());
    await waitFor(() => expect(port.scrollTop).toBe(want));
    await waitFor(() =>
      expect(captureTranscriptView("normalized-reflow")).toMatchObject({
        anchorId: undefined,
        anchorOffset: 0,
        followingBottom,
      }),
    );
    expect(port.querySelector('[data-testid="remaining-content"]')?.getBoundingClientRect().top).toBe(wantOffset);
  },
);

test("a real body restores the same entry and offset after collapse and an older-row prepend", async () => {
  const geometry = {
    width: 500,
    viewportHeight: 500,
    rowHeights: [500, 4500, 0],
    entryBoxes: { "[data-view-anchor-id]": { top: 0, height: 120 } },
  };
  const row = (id: string): TurnModel => ({
    id,
    status: "completed",
    items: [{ id: `${id}-entry`, turnId: id, type: "userMessage", text: id, status: "completed" }],
  });
  const model: ThreadModel = {
    ...makeTranscriptPreviewModel(),
    ref: "semantic",
    threadId: "semantic-thread",
    name: "Semantic",
    status: { type: "idle" },
    modelProvider: "scripted",
    model: "scripted",
    askPending: false,
    pendingEscalations: [],
    turns: [row("current"), row("tail")],
  };
  const config = makeTranscriptDisplayConfig({ kind: "preset", level: "tools" });
  const mounted = await mountReadingBodyTracked({
    geometry,
    model,
    config,
    disclosureScope: "column-a",
    viewId: "column-a",
  });
  const originalPort = mounted.port();
  await act(async () => {
    mounted.notify();
    originalPort.scrollTop = 20;
    fireEvent.scroll(originalPort);
  });
  const capture = captureTranscriptView("column-a");
  expect(capture).toMatchObject({ anchorId: "current-entry", anchorOffset: -20, followingBottom: false });
  if (!capture) throw new Error("body capture is absent");
  mounted.unmount();
  geometry.rowHeights = [500, 500, 4500, 0];
  await mounted.mount({ turns: [row("older"), ...model.turns], initialViewCapture: capture });
  const returnedPort = mounted.port();
  await act(async () => mounted.notify());
  await waitFor(() =>
    expect(captureTranscriptView("column-a")).toMatchObject({ anchorId: "current-entry", anchorOffset: -20 }),
  );
  expect(returnedPort.scrollTop).toBe(520);
  mounted.unmount();
});
