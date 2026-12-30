import type { NavigationSessionSummary, ThreadReadResponse } from "@evener/appwire-client";
import { keyID } from "@evener/appwire-client/state/navigation";
import { deferred } from "@evener/appwire-client/testing/deferred";
import { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { capability, manifest, wireSnapshot } from "@evener/appwire-client/testing/navigation";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { IDBFactory, IDBKeyRange } from "fake-indexeddb";
import { afterEach, beforeEach, expect, test, vi } from "vitest";
import { MotionProvider } from "../../motion";
import { activitySidebarStore, resetActivitySidebarStoreForTests } from "../../shell/activitybar/activitySidebarStore";
import { ClientProvider } from "../../shell/clientContext";
import { StackHost } from "../../shell/mobile/StackHost";
import { NeedsYouProvider } from "../../shell/NeedsYouProvider";
import * as StatusBarModule from "../../shell/statusbar/StatusBar";
import { resetMobileViewportForTests } from "../../shell/useIsMobile";
import { type OpenPaneRecord, resetWorkspaceStoreForTests, workspaceStore } from "../../shell/workspace";
import { resetConnectionStoreForTests } from "../../stores/connection";
import { MutationOutboxIndexedDB } from "../../stores/mutationOutboxIndexedDB";
import { navigationStore, resetNavigationStoreForTests } from "../../stores/navigation/store";
import { activitySummary } from "../../stores/sessionActivityTestUtils";
import { resetThreadsStoreForTests, setMutationStorageForTests, threadsStore } from "../../stores/threads";
import { resetAskDockStoreForTests } from "./composer/askDock/askDockStore";
import { ackAskUserCall } from "./composer/askDock/askDockTestUtils";
import * as ComposerModule from "./composer/Composer";
import { readDraft, writeComposerDraft } from "./composer/draft";
import { resetPendingTurnsStoreForTests } from "./composer/queue/pendingTurnsStore";
import { flushPendingTurnsProjectionForTests } from "./composer/queue/testing/flushPendingTurnsProjection";
import type { SessionPaneParams } from "./Session";
import { resetRecentPositionsForTests } from "./transcript/transcriptReadView";
import "./index";
import { CommittedSession as Session } from "./testing/CommittedSession";
import { replaceEditorText } from "./testing/editor";
import { installMobileViewport } from "./testing/mobileViewport";
import { installTranscriptGeometry } from "./transcript/transcriptReadingGeometryTestUtils";
import { resetTranscriptPagingForTests } from "./transcript/useTranscript";
import "./testing/editorGeometry";
import { connectReadyFakeClient } from "../../testing/connectionTestUtils";
import {
  readResponse,
  renderedTurnIds,
  scrollRootOf,
  stubScrolledAway,
  stubSessionSlots,
  versionedReadResponse,
} from "./sessionTestUtils";

stubSessionSlots();

const NEEDS_YOU_PAGE_KEY = { kind: "section", section: "needs_you", offset: 0, limit: 50 } as const;

function installNeedsYouRows(
  refs: string[],
  remaining = 0,
  overrides: Record<string, Partial<NavigationSessionSummary>> = {},
): void {
  const rows = refs.map((ref) => ({
    ref,
    host_id: "local",
    session_id: ref,
    title: ref,
    project: "Proj",
    state: "awaiting",
    kind: "session",
    live: true,
    children: [],
    ...overrides[ref],
  }));
  const resources = new Map(navigationStore.getState().resources);
  resources.set(keyID(NEEDS_YOU_PAGE_KEY), {
    key: NEEDS_YOU_PAGE_KEY,
    data: { generation_id: "g", revision: 1, sessions: rows, remaining, truncated: false },
    loadedRevision: 1,
    targetRevision: null,
    forceToken: 0,
    etag: '"test"',
    loading: false,
    stale: false,
    error: null,
    generationID: "g",
  });
  const visibleResourceKeys = new Set(navigationStore.getState().visibleResourceKeys);
  visibleResourceKeys.add(keyID(NEEDS_YOU_PAGE_KEY));
  navigationStore.setState({
    mode: "v3",
    resources,
    visibleResourceKeys,
    manifest: {
      key: { kind: "manifest" },
      data: {
        generation_id: "g",
        revision: 1,
        sources: [],
        attentionSummary: { needsYou: refs.length, error: 0, working: 0 },
        sections: { live: { count: 0 }, needs_you: { count: refs.length }, pin_sections: { count: 0 } },
        catalogs: { projects: { count: 0 }, archived_projects: { count: 0 }, test_runs: { count: 0 } },
      },
      loadedRevision: 1,
      targetRevision: null,
      forceToken: 0,
      etag: null,
      loading: false,
      stale: false,
      error: null,
      generationID: "g",
    },
  });
}

function attentionSession(paneId = "attention-pane", ref = "ref_a"): OpenPaneRecord {
  return { id: paneId, type: "session", params: { ref }, slot: "main" };
}

// A live (non-dormant) transcript: the floating stack's flow overlay only
// exists once the transcript subtree mounts.
function attentionRead(ref: string): ThreadReadResponse {
  return versionedReadResponse(ref, {
    turns: [
      {
        id: "turn_attention",
        status: "completed",
        itemsView: "full",
        items: [
          {
            id: "item_attention",
            turnId: "turn_attention",
            type: "agentMessage",
            text: "attention content",
            status: "completed",
          },
        ],
      },
    ],
  });
}

function startAskTurn(fake: FakeClient, ref: string): void {
  fake.emitNotification({
    method: "history/updated",
    params: {
      threadId: `thr_${ref}`,
      ref,
      bootGeneration: "1",
      epoch: 1,
      snapshot: { incarnation: "inc-1", length: 1 },
      turns: [{ id: "turn_ask", status: "inProgress", itemsView: "" }],
    },
  } as never);
  ackAskUserCall(fake, ref, "turn_ask", "item_ask", "call_ask");
}

function approvalRead(ref: string): ThreadReadResponse {
  const read = attentionRead(ref);
  return {
    ...read,
    thread: {
      ...read.thread,
      evener: {
        ...read.thread.evener,
        pendingEscalations: [
          {
            ref,
            threadId: `thr_${ref}`,
            escalationId: "esc_1",
            mode: "workspace-write",
            tool: "shell",
            kind: "shell",
            deniedPath: "/etc/hosts",
          },
        ],
      },
    },
  };
}

// jsdom performs no real layout (every element's offsetHeight is 0, no
// ResizeObserver) - VirtualList's own test suite stubs this for the exact
// same reason (see widgets/virtuallist/virtuallist.test.tsx's file-level
// comment): without it, @tanstack/react-virtual sees a 0px-tall viewport
// and never renders a single row, which wouldn't exercise TurnBlock at all.
const CONTAINER_HEIGHT = 500;

let offsetHeightDescriptor: PropertyDescriptor | undefined;

let mutationStorage: MutationOutboxIndexedDB;

// jsdom computes no layout, so the transcript's scroll port reads as
// zero-tall (every scroll* property is 0). The offsetHeight stub below is what
// gives it a rendered box, which is what scrollMetrics.shouldAutoLoadOlder
// requires before it reads "nothing overflows" as the "too short to fill"
// shape - so a pane rendered here pages on its own, the way a real browser's
// short first page does. LoadOlderRow's own suite drives the geometry and the
// resize re-check explicitly.

beforeEach(() => {
  stubSessionSlots();
  globalThis.indexedDB = new IDBFactory();
  globalThis.IDBKeyRange = IDBKeyRange;
  resetConnectionStoreForTests();
  resetThreadsStoreForTests();
  resetTranscriptPagingForTests();
  resetRecentPositionsForTests();
  resetAskDockStoreForTests();
  resetNavigationStoreForTests();
  resetActivitySidebarStoreForTests();
  resetMobileViewportForTests();
  mutationStorage = new MutationOutboxIndexedDB();
  setMutationStorageForTests(mutationStorage);
  resetPendingTurnsStoreForTests();
  localStorage.clear();
  offsetHeightDescriptor = Object.getOwnPropertyDescriptor(HTMLElement.prototype, "offsetHeight");
  Object.defineProperty(HTMLElement.prototype, "offsetHeight", { configurable: true, value: CONTAINER_HEIGHT });
});

afterEach(() => {
  cleanup();
  resetPendingTurnsStoreForTests();
  resetAskDockStoreForTests();
  resetActivitySidebarStoreForTests();
  resetMobileViewportForTests();
  resetWorkspaceStoreForTests();
  window.history.pushState({}, "", "/");
  vi.useRealTimers();
  vi.unstubAllGlobals();
  if (offsetHeightDescriptor) {
    Object.defineProperty(HTMLElement.prototype, "offsetHeight", offsetHeightDescriptor);
  }
});

function renderAttentionSession(fake: FakeClient, pane: OpenPaneRecord) {
  return render(
    <ClientProvider client={fake}>
      <NeedsYouProvider>
        <Session params={pane.params as SessionPaneParams} paneId={pane.id} focused={false} />
      </NeedsYouProvider>
    </ClientProvider>,
  );
}

// A cold shell knows nothing about who needs the reader, and "Needs you" over
// an unread queue is a claim the client cannot make. The control waits for a
// session; the chord still reaches the queue by demanding its first page.
test("a cold focused conversation shows no control until a session needs the reader", async ({ onTestFinished }) => {
  vi.mocked(ComposerModule.Composer).mockRestore();
  onTestFinished(() => {
    vi.restoreAllMocks();
    stubSessionSlots();
  });
  const fake = connectReadyFakeClient();
  fake.on("thread/read", () => attentionRead("ref_a"));
  const manifestGate = deferred<void>();
  const pageRequests: Array<{ offset?: number; limit?: number }> = [];
  fake.on("evener/navigation/read", (params) => {
    if (params.resource === "manifest") {
      return manifestGate.promise.then(() =>
        wireSnapshot(
          params,
          manifest({
            generation_id: "cold-needs-you",
            sections: { live: { count: 0 }, needs_you: { count: 2 }, pin_sections: { count: 0 } },
          }),
          '"manifest"',
          1,
          "cold-needs-you",
        ),
      );
    }
    if (params.resource === "section" && params.section === "needs_you") {
      pageRequests.push({ offset: params.offset, limit: params.limit });
      return wireSnapshot(
        params,
        {
          sessions: [
            { ref: "ref_a", state: "awaiting" },
            { ref: "ref_b", state: "awaiting" },
          ],
          remaining: 0,
        },
        '"page"',
        1,
        "cold-needs-you",
      );
    }
    throw new Error(`unexpected navigation resource ${params.resource}`);
  });
  const releaseNavigation = navigationStore.init(fake, capability("cold-needs-you"));
  const manifestRead = navigationStore.getState().loadManifest();
  const pane = attentionSession();
  workspaceStore.setState({ panes: [pane], focusedPaneId: pane.id });
  window.history.replaceState({}, "", "/s/ref_a");
  let view: ReturnType<typeof render> | undefined;

  try {
    await waitFor(() => expect(navigationStore.getState().manifest?.loading).toBe(true));
    view = renderAttentionSession(fake, pane);
    await screen.findByRole("textbox", { name: "Message" });
    await flushPendingTurnsProjectionForTests();

    // Unread queue: nothing claims the reader is needed, and no page was
    // spent finding out.
    expect(screen.queryByTestId("next-needs-you")).toBeNull();
    expect(pageRequests).toEqual([]);

    await act(async () => {
      manifestGate.resolve();
      await manifestRead;
    });
    await waitFor(() => expect(pageRequests).toEqual([{ offset: 0, limit: 50 }]));
    await waitFor(() => expect(screen.getByTestId("next-needs-you")).toBeTruthy());
  } finally {
    view?.unmount();
    releaseNavigation();
    manifestGate.resolve();
    await manifestRead;
  }
});

// A failed navigation surface says nothing about who needs the reader, so it
// earns no control. The queue stays reachable: the retry is the reader's own
// chord, and the control arrives when a session does.
test("a failed navigation surface shows no control, and the queue appears once it reads", async ({
  onTestFinished,
}) => {
  vi.mocked(ComposerModule.Composer).mockRestore();
  onTestFinished(() => {
    vi.restoreAllMocks();
    stubSessionSlots();
  });
  const fake = connectReadyFakeClient();
  fake.on("thread/read", () => attentionRead("ref_a"));
  let manifestReads = 0;
  let manifestFails = true;
  const pageRequests: Array<{ offset?: number; limit?: number }> = [];
  fake.on("evener/navigation/read", (params) => {
    if (params.resource === "manifest") {
      manifestReads += 1;
      if (manifestFails) throw new Error("manifest unavailable");
      return wireSnapshot(
        params,
        manifest({
          generation_id: "failed-needs-you",
          sections: { live: { count: 0 }, needs_you: { count: 2 }, pin_sections: { count: 0 } },
        }),
        '"manifest"',
        1,
        "failed-needs-you",
      );
    }
    if (params.resource === "section" && params.section === "needs_you") {
      pageRequests.push({ offset: params.offset, limit: params.limit });
      return wireSnapshot(
        params,
        {
          sessions: [
            { ref: "ref_a", state: "awaiting" },
            { ref: "ref_b", state: "awaiting" },
          ],
          remaining: 0,
        },
        '"page"',
        1,
        "failed-needs-you",
      );
    }
    throw new Error(`unexpected navigation resource ${params.resource}`);
  });
  const releaseNavigation = navigationStore.init(fake, capability("failed-needs-you"));
  const pane = attentionSession("failed-needs-you-pane");
  workspaceStore.setState({ panes: [pane], focusedPaneId: pane.id });
  window.history.replaceState({}, "", "/s/ref_a");
  let view: ReturnType<typeof render> | undefined;

  try {
    await waitFor(() => expect(manifestReads).toBeGreaterThanOrEqual(2));
    await waitFor(() => expect(navigationStore.getState().manifest?.error).toBeTruthy());
    view = renderAttentionSession(fake, pane);
    await screen.findByRole("textbox", { name: "Message" });
    await flushPendingTurnsProjectionForTests();

    expect(screen.queryByTestId("next-needs-you")).toBeNull();
    expect(pageRequests).toEqual([]);

    // Once navigation answers, the queue it names puts the control up.
    manifestFails = false;
    await act(async () => {
      await navigationStore
        .getState()
        .loadManifest()
        .catch(() => undefined);
    });
    await waitFor(() => expect(pageRequests).toEqual([{ offset: 0, limit: 50 }]));
    await waitFor(() => expect(screen.getByTestId("next-needs-you")).toBeTruthy());
  } finally {
    view?.unmount();
    releaseNavigation();
  }
});

test("a reconnect does not flash an empty needs-you control while its manifest reloads", async ({ onTestFinished }) => {
  vi.mocked(ComposerModule.Composer).mockRestore();
  onTestFinished(() => {
    vi.restoreAllMocks();
    stubSessionSlots();
  });
  const firstClient = connectReadyFakeClient();
  firstClient.on("thread/read", () => attentionRead("ref_a"));
  firstClient.on("evener/navigation/read", (params) => {
    if (params.resource !== "manifest") throw new Error(`unexpected navigation resource ${params.resource}`);
    return wireSnapshot(
      params,
      manifest({
        generation_id: "reconnect-old-empty",
        sections: { live: { count: 0 }, needs_you: { count: 0 }, pin_sections: { count: 0 } },
      }),
      '"manifest"',
      1,
      "reconnect-old-empty",
    );
  });
  const releaseFirst = navigationStore.init(firstClient, capability("reconnect-old-empty"));
  const pane = attentionSession("reconnect-empty-pane");
  workspaceStore.setState({ panes: [pane], focusedPaneId: pane.id });
  window.history.replaceState({}, "", "/s/ref_a");
  const replacementClient = new FakeClient("ready");
  const replacementManifestGate = deferred<void>();
  replacementClient.on("evener/navigation/read", (params) => {
    if (params.resource !== "manifest") throw new Error(`unexpected navigation resource ${params.resource}`);
    return replacementManifestGate.promise.then(() =>
      wireSnapshot(
        params,
        manifest({
          generation_id: "reconnect-new-empty",
          sections: { live: { count: 0 }, needs_you: { count: 0 }, pin_sections: { count: 0 } },
        }),
        '"manifest"',
        1,
        "reconnect-new-empty",
      ),
    );
  });
  let releaseReplacement: (() => void) | undefined;
  let replacementManifestRead: Promise<unknown> | undefined;
  let view: ReturnType<typeof render> | undefined;

  try {
    await waitFor(() => expect(navigationStore.getState().manifest?.data?.generation_id).toBe("reconnect-old-empty"));
    view = renderAttentionSession(firstClient, pane);
    await screen.findByRole("textbox", { name: "Message" });
    await flushPendingTurnsProjectionForTests();
    expect(screen.queryByTestId("next-needs-you-next")).toBeNull();

    act(() => {
      releaseReplacement = navigationStore.init(replacementClient, capability("reconnect-new-empty"));
      replacementManifestRead = navigationStore.getState().loadManifest();
    });
    await waitFor(() => expect(navigationStore.getState().manifest?.loading).toBe(true));
    expect(screen.queryByTestId("next-needs-you-next")).toBeNull();
    await act(async () => {
      replacementManifestGate.resolve();
      await replacementManifestRead;
    });
    expect(navigationStore.getState().manifest?.data?.generation_id).toBe("reconnect-new-empty");
    expect(screen.queryByTestId("next-needs-you-next")).toBeNull();
  } finally {
    view?.unmount();
    releaseReplacement?.();
    releaseFirst();
    replacementManifestGate.resolve();
    await replacementManifestRead?.catch(() => undefined);
  }
});

test("mobile: a focused draft stays visible and composition suppression clears without losing the draft", async ({
  onTestFinished,
}) => {
  onTestFinished(installMobileViewport());
  vi.mocked(ComposerModule.Composer).mockRestore();
  onTestFinished(() => {
    vi.restoreAllMocks();
    stubSessionSlots();
  });
  const fake = connectReadyFakeClient();
  fake.on("thread/read", () => attentionRead("ref_a"));
  installNeedsYouRows(["ref_a", "ref_b"]);
  const pane = attentionSession();
  workspaceStore.setState({ panes: [pane], focusedPaneId: pane.id });
  window.history.replaceState({}, "", "/s/ref_a");
  writeComposerDraft("ref_a", { text: "keep this draft", skillNames: [] });

  renderAttentionSession(fake, pane);
  const editor = await screen.findByRole("textbox", { name: "Message" });
  await flushPendingTurnsProjectionForTests();

  // A saved draft does not hide the control, focused or not.
  await waitFor(() => expect(screen.getByTestId("next-needs-you")).toBeTruthy());
  expect(editor.textContent).toContain("keep this draft");
  expect(screen.getByTestId("flow-overlay-attention")).toBeTruthy();
  const composerForm = screen.getByTestId("composer-form");
  expect(
    screen.getByTestId("next-needs-you").compareDocumentPosition(composerForm) & Node.DOCUMENT_POSITION_FOLLOWING,
  ).toBeTruthy();

  // Editor focus alone does not suppress it: a session open autofocuses this
  // editor, and the control must stay available.
  fireEvent.focus(editor);
  await waitFor(() => expect(screen.getByTestId("next-needs-you")).toBeTruthy());

  // An in-progress IME composition suppresses it, and composition end returns
  // it automatically. The slot itself unmounts, not just its content: an
  // empty slot would pad the stack's measured height and its end clearance.
  fireEvent.compositionStart(editor);
  await waitFor(() => expect(screen.queryByTestId("next-needs-you")).toBeNull());
  expect(screen.queryByTestId("flow-overlay-attention")).toBeNull();
  fireEvent.compositionEnd(editor);
  await waitFor(() => expect(screen.getByTestId("next-needs-you")).toBeTruthy());
  expect(within(screen.getByTestId("flow-overlay-attention")).getByTestId("next-needs-you")).toBeTruthy();
  expect(readDraft("ref_a")).toBe("keep this draft");
});

test("mobile: the queue stays above the composer when the scroll arrow appears", async ({ onTestFinished }) => {
  onTestFinished(installMobileViewport());
  vi.mocked(ComposerModule.Composer).mockRestore();
  onTestFinished(() => {
    vi.restoreAllMocks();
    stubSessionSlots();
  });
  const fake = connectReadyFakeClient();
  fake.on("thread/read", () => attentionRead("ref_a"));
  installNeedsYouRows(["ref_a", "ref_b"]);
  // A tall overlay must never add a second composer reserve.
  const originalRect = HTMLElement.prototype.getBoundingClientRect;
  vi.spyOn(HTMLElement.prototype, "getBoundingClientRect").mockImplementation(function (this: HTMLElement) {
    if (this.dataset.testid === "flow-overlay-attention") return { top: -96, bottom: 0, height: 96 } as DOMRect;
    if (this.dataset.testid === "flow-overlay-stack") return { top: -148, bottom: 0, height: 148 } as DOMRect;
    return originalRect.call(this);
  });
  const pane = attentionSession("clearance-pane");
  workspaceStore.setState({ panes: [pane], focusedPaneId: pane.id });
  window.history.replaceState({}, "", "/s/ref_a");

  const view = renderAttentionSession(fake, pane);
  await screen.findByRole("textbox", { name: "Message" });
  await flushPendingTurnsProjectionForTests();
  await waitFor(() => expect(screen.getByTestId("next-needs-you")).toBeTruthy());
  // Only the persistent queue adds clearance at the end of the transcript.
  stubScrolledAway(scrollRootOf(view.container));
  fireEvent.scroll(scrollRootOf(view.container));
  await screen.findByTestId("flow-overlay-pill");
  expect(within(screen.getByTestId("flow-overlay-attention")).getByTestId("next-needs-you")).toBeTruthy();
  expect(screen.getByTestId("transcript-end-clearance").style.height).toBe("96px");

  view.unmount();
});

test("measures the phone footer and publishes --floating-chrome-height on the content column", async ({
  onTestFinished,
}) => {
  onTestFinished(installMobileViewport());
  vi.mocked(ComposerModule.Composer).mockRestore();
  onTestFinished(() => {
    vi.restoreAllMocks();
    stubSessionSlots();
  });
  const fake = connectReadyFakeClient();
  fake.on("thread/read", () => attentionRead("ref_a"));
  const originalRect = HTMLElement.prototype.getBoundingClientRect;
  vi.spyOn(HTMLElement.prototype, "getBoundingClientRect").mockImplementation(function (this: HTMLElement) {
    if (
      typeof this.className === "string" &&
      this.className.includes("footer") &&
      this.querySelector?.('[data-testid="composer-form"]')
    ) {
      return { top: 611, bottom: 844, height: 233, width: 390, left: 0, right: 390 } as DOMRect;
    }
    return originalRect.call(this);
  });
  const pane = attentionSession("mobile-chrome-height-pane");
  workspaceStore.setState({ panes: [pane], focusedPaneId: pane.id });
  window.history.replaceState({}, "", "/s/ref_a");

  const view = renderAttentionSession(fake, pane);
  await screen.findByRole("textbox", { name: "Message" });
  await flushPendingTurnsProjectionForTests();

  await waitFor(() => {
    const owner = [...view.container.querySelectorAll<HTMLElement>("[style]")].find(
      (node) => node.style.getPropertyValue("--floating-chrome-height") !== "",
    );
    expect(owner?.style.getPropertyValue("--floating-chrome-height")).toBe("233px");
  });
  view.unmount();
});

// Each stack slot mounts only while its control would actually render, so
// the stack and its reserved end clearance disappear while nothing floats
// instead of pinning an empty band over the content pane's bottom.
test("nothing floating: the stack and its slots stay unmounted", async () => {
  const fake = connectReadyFakeClient();
  fake.on("thread/read", () => attentionRead("ref_a"));
  const pane = attentionSession("empty-stack-pane");
  workspaceStore.setState({ panes: [pane], focusedPaneId: pane.id });
  window.history.replaceState({}, "", "/s/ref_a");

  renderAttentionSession(fake, pane);
  await screen.findByTestId("composer-slot");
  await flushPendingTurnsProjectionForTests();

  // At rest the reader sits at the bottom with nothing unseen, so the pill
  // renders nothing by its own gate; with no needs-you queue and no manifest
  // the Next control has nothing to offer either.
  expect(screen.queryByTestId("new-content-pill")).toBeNull();
  expect(screen.queryByTestId("next-needs-you")).toBeNull();
  expect(screen.queryByTestId("flow-overlay-stack")).toBeNull();
  expect(screen.queryByTestId("flow-overlay-pill")).toBeNull();
  expect(screen.queryByTestId("flow-overlay-attention")).toBeNull();
  expect(screen.queryByTestId("transcript-end-clearance")).toBeNull();
});

test("desktop keeps the same queue and goal mounted between tasks", async () => {
  vi.mocked(ComposerModule.Composer).mockRestore();
  const fake = connectReadyFakeClient();
  const snapshot = attentionRead("ref_a");
  // A change to goal availability triggers a tool-surface refresh.
  snapshot.thread.evener.goal = { objective: "Verify totals", status: "active", iterations: 0 };
  fake.on("thread/read", () => snapshot);
  installNeedsYouRows(["ref_a", "ref_b"]);
  const pane = attentionSession("next-only-pane");
  workspaceStore.setState({ panes: [pane], focusedPaneId: pane.id });
  window.history.replaceState({}, "", "/s/ref_a");

  renderAttentionSession(fake, pane);
  await screen.findByTestId("composer-form");
  await flushPendingTurnsProjectionForTests();

  const queue = await screen.findByTestId("next-needs-you");
  expect(queue.closest("[data-composer-footer]")).toBeTruthy();
  const target = { ref: "ref_a", threadId: "thr_ref_a" };
  const goal = await screen.findByTestId("current-work-goal");
  for (const done of [0, 1]) {
    act(() => {
      fake.emitNotification({
        method: "evener/task/updated",
        params: { ...target, total: 1, done, current: done ? undefined : { id: 1, description: "Check tax" } },
      });
    });
    await waitFor(() => expect(Boolean(screen.queryByTestId("current-work-task"))).toBe(!done));
    expect(screen.getByTestId("current-work-goal")).toBe(goal);
    expect(screen.getByTestId("next-needs-you")).toBe(queue);
  }
  delete snapshot.thread.evener.goal;
  act(() => {
    fake.emitNotification({ method: "evener/goal/updated", params: { ...target, goal: null } });
  });
  await waitFor(() => expect(screen.queryByTestId("current-work")).toBeNull());
  expect(screen.getByTestId("next-needs-you")).toBe(queue);
});

test("a visible pill mounts its slot without an empty attention slot below it or extra end clearance", async ({
  onTestFinished,
}) => {
  const originalRect = HTMLElement.prototype.getBoundingClientRect;
  vi.spyOn(HTMLElement.prototype, "getBoundingClientRect").mockImplementation(function (this: HTMLElement) {
    if (this.dataset.testid === "flow-overlay-stack" || this.dataset.testid === "flow-overlay-pill") {
      return { top: -56, bottom: 0, height: 56 } as DOMRect;
    }
    return originalRect.call(this);
  });
  onTestFinished(() => {
    vi.restoreAllMocks();
  });
  const fake = connectReadyFakeClient();
  fake.on("thread/read", () => attentionRead("ref_a"));
  const pane = attentionSession("pill-only-pane");
  workspaceStore.setState({ panes: [pane], focusedPaneId: pane.id });
  window.history.replaceState({}, "", "/s/ref_a");

  const view = renderAttentionSession(fake, pane);
  await screen.findByTestId("composer-slot");
  await flushPendingTurnsProjectionForTests();

  const root = scrollRootOf(view.container);
  stubScrolledAway(root);
  fireEvent.scroll(root);
  await waitFor(() => expect(screen.getByTestId("new-content-pill")).toBeTruthy());

  const stack = screen.getByTestId("flow-overlay-stack");
  const pillSlot = screen.getByTestId("flow-overlay-pill");
  expect(stack.contains(pillSlot)).toBe(true);
  expect(pillSlot.contains(screen.getByTestId("new-content-pill"))).toBe(true);
  // No needs-you queue and no manifest: the Next control has nothing to
  // offer, so its slot stays unmounted rather than padding the stack's
  // measured height with an empty row and the flex gap it carries, and the
  // scroll-to-latest pill reserves no trailing end clearance of its own.
  expect(screen.queryByTestId("next-needs-you")).toBeNull();
  expect(within(stack).queryByTestId("flow-overlay-attention")).toBeNull();
  expect(screen.queryByTestId("transcript-end-clearance")).toBeNull();
  view.unmount();
});

// The attention slot's mount gate owns the control's suppression contract: a
// navigation the reader armed before suppression began must not land after
// the gate unmounts the control, exactly as the control's own visible-to-
// hidden effect enforced while it stayed mounted.
test("mobile: a navigation armed before suppression does not land once suppression unmounts the control", async ({
  onTestFinished,
}) => {
  onTestFinished(installMobileViewport());
  vi.mocked(ComposerModule.Composer).mockRestore();
  onTestFinished(() => {
    vi.restoreAllMocks();
    stubSessionSlots();
  });
  const fake = connectReadyFakeClient();
  fake.on("thread/read", (params) => attentionRead(params.ref ?? "ref_a"));
  const sectionGate = deferred<void>();
  let sectionRequested = false;
  let firstPageRead = false;
  fake.on("evener/navigation/read", (params) => {
    if (params.resource === "manifest") {
      return wireSnapshot(
        params,
        manifest({
          generation_id: "delayed-needs-you",
          sections: { live: { count: 0 }, needs_you: { count: 2 }, pin_sections: { count: 0 } },
        }),
        '"manifest"',
        1,
        "delayed-needs-you",
      );
    }
    if (params.resource === "section" && params.section === "needs_you") {
      // The first page answers so the control has a row to offer; the reader's
      // own demand for the second page is the one left in flight.
      if (!firstPageRead) {
        firstPageRead = true;
        return wireSnapshot(
          params,
          { sessions: [{ ref: "ref_a", state: "awaiting" }], remaining: 1 },
          '"page-0"',
          1,
          "delayed-needs-you",
        );
      }
      sectionRequested = true;
      return sectionGate.promise.then(() =>
        wireSnapshot(
          params,
          { sessions: [{ ref: "ref_b", state: "awaiting" }], remaining: 0 },
          '"page-1"',
          1,
          "delayed-needs-you",
        ),
      );
    }
    throw new Error(`unexpected navigation resource ${params.resource}`);
  });
  const releaseNavigation = navigationStore.init(fake, capability("delayed-needs-you"));
  const pane = attentionSession("delayed-needs-you-pane");
  workspaceStore.setState({ panes: [pane], focusedPaneId: pane.id });
  window.history.replaceState({}, "", "/s/ref_a");
  const view = renderAttentionSession(fake, pane);

  try {
    const editor = await screen.findByRole("textbox", { name: "Message" });
    await flushPendingTurnsProjectionForTests();
    const next = await screen.findByTestId("next-needs-you-next");

    // The Next click arms a navigation whose page read stays pending: the last
    // loaded row has no known successor, so it asks for the rest of the queue.
    fireEvent.click(next);
    await waitFor(() => expect(sectionRequested).toBe(true));

    // Suppression starts mid-flight and unmounts the control.
    fireEvent.compositionStart(editor);
    await waitFor(() => expect(screen.queryByTestId("next-needs-you")).toBeNull());

    // The delayed page reply arrives while the reader is mid-composition: it
    // must not navigate their pane away.
    await act(async () => {
      sectionGate.resolve(undefined);
    });
    expect(window.location.pathname).toBe("/s/ref_a");

    // Suppression clearing returns the control with the queue intact.
    fireEvent.compositionEnd(editor);
    await waitFor(() => expect(screen.getByTestId("next-needs-you")).toBeTruthy());
    expect(window.location.pathname).toBe("/s/ref_a");
  } finally {
    view.unmount();
    releaseNavigation();
  }
});

test("a direct leaf session counts the whole agent tree in its footer", async ({ onTestFinished }) => {
  vi.mocked(StatusBarModule.StatusBar).mockRestore();
  onTestFinished(() => {
    vi.restoreAllMocks();
    stubSessionSlots();
  });
  const fake = connectReadyFakeClient();
  fake.on("thread/read", () => attentionRead("ref_a"));
  fake.on("evener/thread/activity/read", ({ ref, scope }) => {
    const data = activitySummary(ref, scope);
    return {
      ...data,
      context: ref === "ref_a" ? { ...data.context, parentRef: "parent", rootRef: "root" } : data.context,
      delegates: {
        known: true,
        total: ref === "root" ? 4 : 0,
        active: 0,
        failed: 0,
        completed: ref === "root" ? 4 : 0,
      },
    };
  });
  const pane = attentionSession("tree-pane");
  workspaceStore.setState({ panes: [pane], focusedPaneId: pane.id });
  renderAttentionSession(fake, pane);
  await screen.findByText("attention content");
  await waitFor(() => expect(screen.getByTitle(/Agents/).title).toContain("4"));
});

test("pressing a different transcript retargets the dismissed Overview without opening it", async () => {
  const fake = connectReadyFakeClient();
  fake.on("thread/read", () => attentionRead("ref_a"));
  const pane = attentionSession("owner-pane");
  workspaceStore.setState({ panes: [pane], focusedPaneId: pane.id });
  renderAttentionSession(fake, pane);
  const transcript = await screen.findByTestId("transcript-virtual-list");
  act(() => activitySidebarStore.setState({ open: false, dismissed: { ref: "ref_b", tab: "jobs" } }));
  await userEvent.setup().pointer({ target: transcript, keys: "[MouseLeft]" });
  expect(activitySidebarStore.getState()).toMatchObject({ open: false, dismissed: { ref: "ref_a" } });
});

test("mobile: the measured clearance does not toggle New Content or move an end-following reader", async ({
  onTestFinished,
}) => {
  onTestFinished(installMobileViewport());
  vi.mocked(ComposerModule.Composer).mockRestore();
  onTestFinished(() => {
    vi.restoreAllMocks();
    stubSessionSlots();
  });
  const fake = connectReadyFakeClient();
  fake.on("thread/read", () => attentionRead("ref_a"));
  installNeedsYouRows(["ref_a", "ref_b"]);
  // The measured footer changes independently of the transcript.
  let stackHeight = 0;
  const originalRect = HTMLElement.prototype.getBoundingClientRect;
  vi.spyOn(HTMLElement.prototype, "getBoundingClientRect").mockImplementation(function (this: HTMLElement) {
    if (this.hasAttribute("data-composer-footer")) {
      return { top: -stackHeight, bottom: 0, height: stackHeight } as DOMRect;
    }
    return originalRect.call(this);
  });
  // Real scroll geometry: one 600 px turn in a 400 px port, with the trailing
  // clearance row measured at the stack's height. installTranscriptGeometry's
  // notify() is the browser's resize delivery, including the new row's own
  // measurement on the frame after it mounts.
  const geometry = installTranscriptGeometry(() => ({
    width: 760,
    viewportHeight: 400,
    // The turn's item row, its footer row (zero-height, as measured), and the
    // synthetic clearance row.
    rowHeights: [600, 0, stackHeight],
  }));
  try {
    const pane = attentionSession("clearance-pill-pane");
    workspaceStore.setState({ panes: [pane], focusedPaneId: pane.id });
    window.history.replaceState({}, "", "/s/ref_a");
    renderAttentionSession(fake, pane);
    await screen.findByRole("textbox", { name: "Message" });
    await flushPendingTurnsProjectionForTests();
    const section = screen.getByTestId("transcript-virtual-list");
    const port = section.firstElementChild as HTMLElement;
    await act(async () => geometry.notify());

    // The pill is the only surface for the unseen count, and NewContentPill
    // renders itself whenever the count is above zero even while `visible` is
    // false. A missing pill therefore asserts both halves: still hidden, and
    // the count still zero.
    const expectEndUnchanged = () => {
      expect(screen.queryByTestId("new-content-pill")).toBeNull();
      // Still at the true end, not merely at an unchanged offset: this is the
      // position the re-pin has to move as the clearance grows and shrinks.
      expect(port.scrollTop).toBe(port.scrollHeight - port.clientHeight);
    };

    // One turn, already at the end (600 - 400), no clearance yet.
    expect(renderedTurnIds()).toEqual(["turn_attention"]);
    expect(screen.queryByTestId("transcript-end-clearance")).toBeNull();
    expect(port.scrollTop).toBe(200);
    expectEndUnchanged();

    stackHeight = 96;
    await act(async () => geometry.notify());
    expect(screen.queryByTestId("transcript-end-clearance")).toBeNull();
    expect(port.scrollTop).toBe(200);
    // No transcript item or turn left the projection for the clearance.
    expect(renderedTurnIds()).toEqual(["turn_attention"]);
    expectEndUnchanged();

    stackHeight = 0;
    await act(async () => geometry.notify());
    await act(async () => geometry.notify());
    expect(screen.queryByTestId("transcript-end-clearance")).toBeNull();
    expect(port.scrollTop).toBe(200);
    expectEndUnchanged();
  } finally {
    geometry.restore();
  }
});

test("mobile: a pending question suppresses the control and returns automatically", async ({ onTestFinished }) => {
  onTestFinished(installMobileViewport());
  vi.mocked(ComposerModule.Composer).mockRestore();
  onTestFinished(() => {
    vi.restoreAllMocks();
    stubSessionSlots();
  });
  const fake = connectReadyFakeClient();
  fake.on("thread/read", () => attentionRead("ref_a"));
  installNeedsYouRows(["ref_a", "ref_b"]);
  const pane = attentionSession("question-pane");
  workspaceStore.setState({ panes: [pane], focusedPaneId: pane.id });
  window.history.replaceState({}, "", "/s/ref_a");

  renderAttentionSession(fake, pane);
  await screen.findByRole("textbox", { name: "Message" });
  await flushPendingTurnsProjectionForTests();
  await waitFor(() => expect(screen.getByTestId("next-needs-you")).toBeTruthy());

  act(() => startAskTurn(fake, "ref_a"));
  expect(await screen.findByRole("button", { name: "Skip for now" })).toBeTruthy();
  expect(screen.queryByTestId("next-needs-you")).toBeNull();
  act(() =>
    fake.emitNotification({
      method: "thread/status/changed",
      params: { threadId: "thr_ref_a", ref: "ref_a", status: { type: "idle" }, askPending: false },
    } as never),
  );
  await waitFor(() => expect(screen.getByTestId("next-needs-you")).toBeTruthy());
  expect(screen.queryByRole("button", { name: "Skip for now" })).toBeNull();
});

test("mobile: a pending approval suppresses the control and returns when it resolves", async ({ onTestFinished }) => {
  onTestFinished(installMobileViewport());
  vi.mocked(ComposerModule.Composer).mockRestore();
  onTestFinished(() => {
    vi.restoreAllMocks();
    stubSessionSlots();
  });
  const fake = connectReadyFakeClient();
  fake.on("thread/read", () => approvalRead("ref_a"));
  fake.on("evener/sandbox/escalation/resolve", () => ({}));
  installNeedsYouRows(["ref_a", "ref_b"]);
  const pane = attentionSession("approval-pane");
  workspaceStore.setState({ panes: [pane], focusedPaneId: pane.id });
  window.history.replaceState({}, "", "/s/ref_a");

  renderAttentionSession(fake, pane);
  await screen.findByRole("textbox", { name: "Message" });
  await flushPendingTurnsProjectionForTests();
  // The approval has to be in the hydrated model before the control's absence
  // counts as suppression, or this case can pass while the model is still
  // loading and then resolve an approval the read installs afterwards.
  await screen.findByRole("group", { name: "Sandbox approval" });
  expect(await screen.findByRole("button", { name: "Skip for now" })).toBeTruthy();
  expect(screen.queryByTestId("next-needs-you")).toBeNull();

  await act(async () => {
    await threadsStore.getState().resolveEscalation("ref_a", "esc_1", true);
  });
  await waitFor(() => expect(screen.queryByRole("group", { name: "Sandbox approval" })).toBeNull());
  await waitFor(() => expect(screen.getByTestId("next-needs-you")).toBeTruthy());
  expect(screen.queryByRole("button", { name: "Skip for now" })).toBeNull();
});

test("a dormant transcript gets the same attention affordance without a fake transcript", async ({
  onTestFinished,
}) => {
  vi.mocked(ComposerModule.Composer).mockRestore();
  onTestFinished(() => {
    vi.restoreAllMocks();
    stubSessionSlots();
  });
  const fake = connectReadyFakeClient();
  fake.on("thread/read", () => readResponse("ref_a", { turns: [] }));
  installNeedsYouRows(["ref_a", "ref_b"]);
  const pane = attentionSession("dormant-pane");
  workspaceStore.setState({ panes: [pane], focusedPaneId: pane.id });
  window.history.replaceState({}, "", "/s/ref_a");

  renderAttentionSession(fake, pane);
  await screen.findByRole("textbox", { name: "Message" });
  await flushPendingTurnsProjectionForTests();
  await waitFor(() => expect(screen.getByTestId("next-needs-you")).toBeTruthy());

  expect(screen.queryByTestId("transcript-virtual-list")).toBeNull();
  expect(screen.getByTestId("next-needs-you").closest("[data-composer-footer]")).toBeTruthy();
});

// The real browser guard measured the floating control's absence at every
// width below 900px (320, 390, 700, 899) while a session was focused and the
// needs-you tier was populated. The desktop cascade grants the control through
// the focused leaf's keyboard-scroll pane id; the phone host renders exactly
// one pane, its focused session, through the same pane registry. This mounts
// that host shape over a focused session and asks the same question the
// browser did: is Next there?
test.for(["main", "secondary"] as const)(
  "the mobile stack offers attention navigation over its focused %s session",
  async (slot, { onTestFinished }) => {
    vi.mocked(ComposerModule.Composer).mockRestore();
    onTestFinished(() => {
      vi.restoreAllMocks();
      stubSessionSlots();
    });
    onTestFinished(installMobileViewport());
    const fake = connectReadyFakeClient();
    fake.on("thread/read", () => attentionRead("ref_a"));
    installNeedsYouRows(["ref_a", "ref_b"]);
    const pane = { ...attentionSession("mobile-attention-pane"), slot };
    const panes = slot === "main" ? [pane] : [attentionSession("source", "ref_source"), pane];
    workspaceStore.setState({ panes, focusedPaneId: pane.id });
    window.history.replaceState({}, "", "/s/ref_a");

    render(
      <ClientProvider client={fake}>
        <NeedsYouProvider>
          <StackHost />
        </NeedsYouProvider>
      </ClientProvider>,
    );
    await act(async () => await vi.dynamicImportSettled());
    await screen.findByRole("textbox", { name: "Message" });
    await flushPendingTurnsProjectionForTests();
    await waitFor(() => expect(screen.getByTestId("next-needs-you-next")).toBeTruthy());
  },
);

// The phone layout leaves the bottom surface to the composer.
test("the phone session opens its live Jobs count from Overview above a composer-only footer", async ({
  onTestFinished,
}) => {
  vi.mocked(ComposerModule.Composer).mockRestore();
  onTestFinished(() => {
    vi.restoreAllMocks();
    stubSessionSlots();
  });
  onTestFinished(installMobileViewport());
  const fake = connectReadyFakeClient();
  fake.on("thread/read", () => attentionRead("ref_a"));
  fake.on("evener/thread/activity/read", ({ ref, scope }) => ({
    ...activitySummary(ref, scope),
    jobs: { known: true, active: 1, total: 3, completed: 2, failed: 0 },
  }));
  const pane = attentionSession("mobile-chrome-pane");
  workspaceStore.setState({ panes: [pane], focusedPaneId: pane.id });
  window.history.replaceState({}, "", "/s/ref_a");

  render(
    <ClientProvider client={fake}>
      <MotionProvider>
        <NeedsYouProvider>
          <StackHost />
        </NeedsYouProvider>
      </MotionProvider>
    </ClientProvider>,
  );
  await act(async () => await vi.dynamicImportSettled());
  const editor = await screen.findByRole("textbox", { name: "Message" });
  // Wait for the transcript's content before reading the control row.
  await screen.findByText("attention content");
  await flushPendingTurnsProjectionForTests();
  act(() => editor.focus());
  act(() => replaceEditorText(editor, "draft"));

  // No footer strip under the composer on a phone.
  expect(screen.queryByTestId("pane-edge-footer")).toBeNull();
  expect(screen.queryByTestId("statusbar")).toBeNull();

  const form = screen.getByTestId("composer-form");
  expect(form.querySelector('[data-testid="composer-attach"]')).toBeTruthy();
  expect(form.querySelector('[data-testid="composer-submit"]')).toBeTruthy();

  const user = userEvent.setup();
  const overview = screen.getByRole("button", { name: "Overview" });
  await user.click(overview);
  const sidebar = await screen.findByTestId("activity-sidebar");
  const jobs = await within(sidebar).findByRole("tab", { name: /Jobs, 1 of 3 running/ });
  await user.click(jobs);
  expect(activitySidebarStore.getState()).toMatchObject({ open: true, ref: "ref_a", tab: "jobs" });
  await waitFor(() => expect(sidebar.contains(document.activeElement)).toBe(true));
  await user.keyboard("{Escape}");
  await waitFor(() => expect(document.activeElement).toBe(overview));
});

test("live ACP choices submit the offered option to the viewed session", async () => {
  const fake = connectReadyFakeClient();
  const pane = attentionSession("acp", "host:workspace");
  const ref = "host:workspace";
  fake.on("thread/read", () => attentionRead(ref));
  const choices: unknown[] = [];
  fake.on("evener/acp/permission/resolve", (p) => {
    choices.push(p);
    return {};
  });
  workspaceStore.setState({ panes: [pane], focusedPaneId: pane.id });
  renderAttentionSession(fake, pane);
  await waitFor(() => expect(threadsStore.getState().threads.has(ref)).toBe(true));
  const selected = { optionId: "deny/once.9", name: "Skip this save", kind: "reject_once" };
  const permission = {
    requestId: "boot.17",
    title: "Save report",
    options: [{ optionId: "yes!36", name: "Do this save", kind: "allow_once" }, selected],
  };
  const target = { ref, threadId: `thr_${ref}` };
  act(() =>
    fake.emitNotification({
      method: "evener/acp/permissions/changed",
      params: { ...target, permissions: [permission] },
    }),
  );
  await waitFor(() => expect(threadsStore.getState().threads.get(ref)?.pendingAcpPermissions).toEqual([permission]));
  const button = screen.getByRole("button", { name: selected.name });

  fireEvent.click(button);
  await waitFor(() => expect(choices).toEqual([{ ref, requestId: permission.requestId, optionId: selected.optionId }]));
  act(() => fake.emitNotification({ method: "evener/acp/permissions/changed", params: target }));
  await waitFor(() => expect(screen.queryByRole("button", { name: selected.name })).toBeNull());
});

test("a failed live ACP permission choice uses the shared error notice", async () => {
  const fake = connectReadyFakeClient();
  const pane = attentionSession("acp", "host:workspace");
  const ref = "host:workspace";
  fake.on("thread/read", () => attentionRead(ref));
  fake.on("evener/acp/permission/resolve", () => Promise.reject(new Error("permission fixture failed")));
  workspaceStore.setState({ panes: [pane], focusedPaneId: pane.id });
  renderAttentionSession(fake, pane);
  await waitFor(() => expect(threadsStore.getState().threads.has(ref)).toBe(true));
  const selected = { optionId: "deny/once.9", name: "Skip this save", kind: "reject_once" };
  const permission = {
    requestId: "boot.17",
    title: "Save report",
    options: [{ optionId: "yes!36", name: "Do this save", kind: "allow_once" }, selected],
  };
  act(() =>
    fake.emitNotification({
      method: "evener/acp/permissions/changed",
      params: { ref, threadId: `thr_${ref}`, permissions: [permission] },
    }),
  );
  const button = await screen.findByRole("button", { name: selected.name });
  fireEvent.click(button);
  const alert = await screen.findByRole("alert");
  expect(alert.tagName).toBe("DIV");
  expect(within(alert).queryByRole("button")).toBeNull();
  expect((button as HTMLButtonElement).disabled).toBe(false);
});

// A turn stopped on send_and_await_answer is a session that needs you: the
// Next control's list carries it with its own reason while the composer keeps
// the reply surface.
test("Next needs you lists an awaited answer as needing you", async ({ onTestFinished }) => {
  vi.mocked(ComposerModule.Composer).mockRestore();
  onTestFinished(() => {
    vi.restoreAllMocks();
    stubSessionSlots();
  });
  const fake = connectReadyFakeClient();
  fake.on("thread/read", () => attentionRead("ref_a"));
  installNeedsYouRows(["ref_a", "ref_b", "ref_c"], 0, { ref_b: { awaiting_answer: true } });
  const pane = attentionSession("awaited-answer-pane");
  workspaceStore.setState({ panes: [pane], focusedPaneId: pane.id });
  window.history.replaceState({}, "", "/s/ref_a");

  renderAttentionSession(fake, pane);
  await screen.findByRole("textbox", { name: "Message" });
  await flushPendingTurnsProjectionForTests();
  await waitFor(() => expect(screen.getByTestId("next-needs-you")).toBeTruthy());

  fireEvent.click(screen.getByTestId("next-needs-you-more"));
  const listed = screen.getAllByTestId("next-needs-you-row").find((item) => item.getAttribute("data-ref") === "ref_b");
  expect(listed?.getAttribute("data-reason")).toBe("awaitingAnswer");
});

test("an ACP choice stays pending across transcript virtualization and a rejection allows retry", async () => {
  const geometry = installTranscriptGeometry(() => ({
    width: 760,
    viewportHeight: 400,
    rowHeights: Array(100).fill(100),
  }));
  try {
    const fake = connectReadyFakeClient();
    const ref = "host:workspace";
    const pane = attentionSession("acp", ref);
    const read = versionedReadResponse(ref, {
      turns: Array.from({ length: 32 }, (_, i) => ({
        id: `turn_${i}`,
        status: "completed" as const,
        itemsView: "full" as const,
        items: [
          {
            id: `item_${i}`,
            turnId: `turn_${i}`,
            type: "agentMessage" as const,
            text: String(i),
            status: "completed" as const,
          },
        ],
      })),
    });
    const deny = { optionId: "deny", name: "Deny", kind: "reject_once" };
    const allow = { optionId: "allow", name: "Allow", kind: "allow_once" };
    const permission = { requestId: "boot.17", title: "Save report", options: [deny, allow] };
    fake.on("thread/read", () => read);
    const reply = deferred<void>();
    const choices: unknown[] = [];
    fake.on("evener/acp/permission/resolve", async (params) => {
      choices.push(params);
      if (choices.length === 1) await reply.promise;
      return {};
    });
    workspaceStore.setState({ panes: [pane], focusedPaneId: pane.id });
    renderAttentionSession(fake, pane);
    const port = (await screen.findByTestId("transcript-virtual-list")).firstElementChild as HTMLElement;
    act(() =>
      fake.emitNotification({
        method: "evener/acp/permissions/changed",
        params: { ref, threadId: `thr_${ref}`, permissions: [permission] },
      }),
    );
    const scroll = async (top: number) => {
      await act(async () => {
        port.scrollTop = top;
        geometry.notify();
      });
    };
    await scroll(port.scrollHeight);
    const button = await screen.findByRole("button", { name: deny.name });
    fireEvent.click(button);
    await waitFor(() => expect(choices).toHaveLength(1));
    await scroll(0);
    await waitFor(() => expect(button.isConnected).toBe(false));
    await scroll(port.scrollHeight);
    const other = (await screen.findByRole("button", { name: allow.name })) as HTMLButtonElement;
    expect(other.disabled).toBe(true);
    fireEvent.click(other);
    expect(choices).toHaveLength(1);
    await act(async () => reply.reject(new Error("failed")));
    await screen.findByRole("alert");
    fireEvent.click(screen.getByRole("button", { name: deny.name }));
    await waitFor(() => expect(choices).toHaveLength(2));
  } finally {
    geometry.restore();
  }
});
