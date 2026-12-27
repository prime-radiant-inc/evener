import { act, cleanup, fireEvent, renderHook, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { useState } from "react";
import { afterEach, beforeAll, beforeEach, describe, expect, onTestFinished, test, vi } from "vitest";
import { ALL_CAPABILITIES as CAPS } from "../../threadTestUtils";
import "../../panes/sessionPanels";
import "../../panes/session";
import {
  ACTIONS,
  makeTranscriptDisplayConfig,
  rebindAction,
  restoreDefaultBinding,
  WireError,
} from "@evener/appwire-client";
import { resetComposerFocusStoreForTests, useComposerFocusRequest } from "../../panes/session/composer/composerFocus";
import { resetQuoteInsertStoreForTests, useQuoteInsertRequest } from "../../panes/session/composer/quoteInsert";
import { resetFindRequestsForTests, useFindRequest } from "../../panes/session/find/findRequest";
import { resetTranscriptPagingForTests } from "../../panes/session/transcript/useTranscript";
import "../../panes/sessionPanels";
import type {
  ItemModel,
  NavigationSessionSummary,
  SearchHit,
  SearchResponse,
  SearchResult,
  SearchSnippetPart,
  ThreadItemPosition,
  ThreadModel,
  ThreadReadResponse,
  TurnModel,
} from "@evener/appwire-client";
import { keyID } from "@evener/appwire-client/state/navigation";
import { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { manifest } from "@evener/appwire-client/testing/navigation";
import { wireThread } from "@evener/appwire-client/testing/notifications";
import { IDBFactory } from "fake-indexeddb";
import { keybindingsRegistry } from "../../keybindings/appRegistry";
import { Composer } from "../../panes/session/composer/Composer";
import { refreshPendingTurnsProjection } from "../../panes/session/composer/queue/pendingTurnsStore";
import { flushPendingTurnsProjectionForTests } from "../../panes/session/composer/queue/testing/flushPendingTurnsProjection";
import { createTestComposerSource } from "../../panes/session/testing/composerSource";
import { installLocalStorage, MemoryStorage } from "../../storageTestUtils";
import { useCommandCatalog } from "../../stores/commandCatalog";
import { connectionStore, resetConnectionStoreForTests } from "../../stores/connection";
import { MutationOutboxIndexedDB } from "../../stores/mutationOutboxIndexedDB";
import { navigationStore, resetNavigationStoreForTests } from "../../stores/navigation/store";
import { resetThreadsStoreForTests, setMutationStorageForTests, threadsStore } from "../../stores/threads";
import { resetTranscriptDisplayStoreForTests, transcriptDisplayStore } from "../../stores/transcriptDisplay";
import { chordLabel, Dialog, Toast } from "../../widgets";
import chipStyles from "../../widgets/chip/chip.module.css";
import { noteMermaidRender, resetMermaidRenderStateForTests } from "../../widgets/mermaid/renderState";
import { getToasts, resetToastStoreForTests } from "../../widgets/toast/store";
import { currentAttentionEntryToken } from "../attentionHistory";
import { NeedsYouProvider } from "../NeedsYouProvider";
import { updateNeedsYouPage } from "../needsYouTestUtils";
import { captureNewTabs, NEW_TAB_POLICY, openedNewTab } from "../openInNewTab.testSupport";
import { navigate } from "../routing";
import { isPaneOpen, resetWorkspaceStoreForTests, workspaceStore } from "../workspace";
import { CommandPalette, commandErrorMessage } from "./CommandPalette";
import { closePalette, openPalette, openSearchPalette, paletteStore } from "./paletteController";
import {
  helpChords,
  paletteIndirectRows,
  paletteNestedRows,
  paletteRowsOfKind,
  paletteSection,
  renderPalette as render,
  scriptSearch,
  scriptSearchFailure,
} from "./paletteTestUtils";

beforeAll(() => {
  installLocalStorage(new MemoryStorage());
});

function testModel(overrides: Partial<ThreadModel> = {}): ThreadModel {
  const { jobsTreeRevision = null, ...rest } = overrides;
  return {
    ref: "ref_a",
    threadId: "thr_a",
    name: "",
    status: { type: "idle" },
    modelProvider: "anthropic",
    model: "claude",
    visionModel: "",
    askPending: false,
    awaitingAnswer: false,
    pendingEscalations: [],
    turns: [],
    queue: null,
    tasks: null,
    jobsUpdatedAt: null,
    lastFrameAt: 0,
    capabilities: CAPS,
    goal: null,
    humanNote: "",
    agentNote: "",
    sessionUrls: [],
    contextUsed: 0,
    contextWindow: 0,
    contextPressure: 0,
    contextAssumed: false,
    compactionThreshold: 0,
    usage: null,
    workMillis: 0,
    reasoningEffortLevels: [],
    supportsReasoning: false,
    cwd: "/tmp/project",
    ...rest,
    jobsTreeRevision,
  };
}

function item(id: string, text: string): ItemModel {
  return { id, turnId: "t1", type: "agentMessage", text };
}
function reasoningItem(id: string, text: string): ItemModel {
  return { id, turnId: "t1", type: "reasoning", text: "", status: "completed", reasoningSummaries: [[text]] };
}
function actionItem(id: string, rationale: string): ItemModel {
  return {
    id,
    turnId: "t1",
    type: "commandExecution",
    text: "",
    status: "completed",
    toolName: "shell",
    description: rationale,
  };
}
function turn(items: ItemModel[]): TurnModel {
  return { id: "t1", status: "completed", items };
}

function FindProbe() {
  const request = useFindRequest("ref_a", "p1");
  return <div data-testid="find-request" data-query={request?.query ?? ""} data-item={request?.itemId ?? ""} />;
}

function focusSession(ref: string, overrides: Partial<ThreadModel> = {}): void {
  workspaceStore.setState({
    panes: [{ id: "p1", type: "session", params: { ref }, slot: "main" }],
    focusedPaneId: "p1",
  });
  threadsStore.setState({ threads: new Map([[ref, testModel({ ref, ...overrides })]]) });
}

beforeEach(() => {
  paletteStore.setState({ open: false, query: "", searchFirst: false, openSeq: 0 });
  resetTranscriptPagingForTests();
  resetConnectionStoreForTests();
  useCommandCatalog.setState(useCommandCatalog.getInitialState());
  resetToastStoreForTests();
  resetThreadsStoreForTests();
  resetWorkspaceStoreForTests();
  resetNavigationStoreForTests();
  resetQuoteInsertStoreForTests();
  resetComposerFocusStoreForTests();
  resetTranscriptDisplayStoreForTests();
  resetMermaidRenderStateForTests();
  resetFindRequestsForTests();
  localStorage.clear();
  window.history.pushState({}, "", "/");
  // Keep viewport tests isolated from direct matchMedia assignments.
  // @ts-expect-error each test starts without matchMedia.
  delete window.matchMedia;
});
afterEach(() => {
  cleanup();
  resetTranscriptPagingForTests();
  resetTranscriptDisplayStoreForTests();
  resetMermaidRenderStateForTests();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

// --- T1 behaviors preserved ---

test("renders no overlay while the palette store is closed", () => {
  render(
    <NeedsYouProvider>
      <CommandPalette />
    </NeedsYouProvider>,
  );
  expect(screen.queryByRole("dialog")).toBeNull();
});

test("opens an overlay named 'Command palette' when the store opens", () => {
  render(
    <NeedsYouProvider>
      <CommandPalette />
    </NeedsYouProvider>,
  );
  act(() => openPalette());
  expect(screen.getByRole("dialog", { name: "Command palette" })).toBeTruthy();
});

test("Escape closes the overlay when no command is selected", async () => {
  const user = userEvent.setup();
  render(
    <NeedsYouProvider>
      <CommandPalette />
    </NeedsYouProvider>,
  );
  act(() => openPalette());
  await user.keyboard("{Escape}");
  expect(screen.queryByRole("dialog")).toBeNull();
  expect(paletteStore.getState().open).toBe(false);
});

// --- empty-query view: needs-you sessions (UX fix) ------------------------

function needsYouRows(): NavigationSessionSummary[] {
  return [
    {
      ref: "local:ny1",
      host_id: "local",
      session_id: "ny1",
      title: "Session A",
      project: "P",
      state: "awaiting",
      kind: "session",
      live: true,
      children: [],
    },
    {
      ref: "local:ny2",
      host_id: "local",
      session_id: "ny2",
      title: "Session B",
      project: "P",
      state: "awaiting",
      kind: "session",
      live: true,
      children: [],
    },
  ];
}
function setNeedsYouRows(rows: NavigationSessionSummary[] | null): void {
  const key = { kind: "section", section: "needs_you", offset: 0, limit: 50 } as const;
  navigationStore.setState({
    mode: "v3",
    clientGenerationID: "generation_test",
    visibleResourceKeys: rows === null ? new Set<string>() : new Set([keyID(key)]),
    resources:
      rows === null
        ? new Map()
        : new Map([
            [
              keyID(key),
              {
                key,
                data: { generation_id: "generation_test", revision: 1, sessions: rows, remaining: 0, truncated: false },
                loadedRevision: 1,
                targetRevision: null,
                forceToken: 0,
                etag: "etag",
                loading: false,
                stale: false,
                error: null,
                generationID: "generation_test",
              },
            ],
          ]),
  });
}

test("the empty-query view lists needs-you sessions when any exist", () => {
  setNeedsYouRows(needsYouRows());
  render(
    <NeedsYouProvider>
      <CommandPalette />
    </NeedsYouProvider>,
  );
  act(() => openPalette());

  expect(paletteSection("needs-you")).not.toBeNull();
  const rows = paletteRowsOfKind("needsYou");
  expect(rows).toEqual([
    screen.getByRole("option", { name: /Session A/i }),
    screen.getByRole("option", { name: /Session B/i }),
  ]);
});

// An approval blocks its turn mid-tool, so the row's wire state stays
// "active": the dot must read approval_pending, not the state alone.
test("a needs-you row waiting on an approval shows a needs-you dot, not a working one", () => {
  setNeedsYouRows(
    needsYouRows().map((row) => (row.ref === "local:ny1" ? { ...row, state: "active", approval_pending: true } : row)),
  );
  render(
    <NeedsYouProvider>
      <CommandPalette />
    </NeedsYouProvider>,
  );
  act(() => openPalette());

  const option = screen.getByRole("option", { name: /Session A/i });
  expect(within(option).getByRole("img", { name: "Needs you" })).toBeTruthy();
});

test.each(["Enter", "click"] as const)(
  "%s on a valid needs-you row closes the palette and opens that session once",
  async (activation) => {
    const user = userEvent.setup();
    setNeedsYouRows(needsYouRows());
    focusSession("ref_source");
    const sourcePaneId = workspaceStore.getState().focusedPaneId;
    render(
      <NeedsYouProvider>
        <CommandPalette />
      </NeedsYouProvider>,
    );
    act(() => openPalette());
    const historyLength = window.history.length;
    const row = screen.getByRole("option", { name: /Session A/i });

    if (activation === "Enter") await user.keyboard("{Enter}");
    else await user.click(row);

    await waitFor(() => expect(window.location.pathname).toBe("/s/local%3Any1"));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    expect(window.history.length).toBe(historyLength + 1);
    expect(currentAttentionEntryToken()).not.toBeNull();
    expect(
      workspaceStore.getState().panes.find((pane) => (pane.params as { ref?: unknown }).ref === "ref_source")?.id,
    ).toBe(sourcePaneId);
  },
);

test.each(["Enter", "click"] as const)(
  "%s on a refreshing needs-you row is refused until the page settles",
  async (activation) => {
    const user = userEvent.setup();
    setNeedsYouRows(needsYouRows());
    focusSession("ref_source");
    // The controller publishes this row as selectable:false, refreshState
    // "refreshing" while its page revalidates.
    updateNeedsYouPage(0, { stale: true, loading: true });
    render(
      <NeedsYouProvider>
        <CommandPalette />
      </NeedsYouProvider>,
    );
    act(() => openPalette());
    const historyLength = window.history.length;
    const refused = screen.getByRole("option", { name: /Session A/i });

    expect(refused.getAttribute("aria-disabled")).toBe("true");
    expect(refused.getAttribute("data-refresh-state")).toBe("refreshing");

    if (activation === "Enter") await user.keyboard("{Enter}");
    else await user.click(refused);

    expect(paletteStore.getState().open).toBe(true);
    expect(screen.getByRole("dialog", { name: "Command palette" })).toBeTruthy();
    expect(window.location.pathname).toBe("/");
    expect(window.history.length).toBe(historyLength);

    act(() => updateNeedsYouPage(0, { stale: false, loading: false, error: null }));
    await waitFor(() =>
      expect(screen.getByRole("option", { name: /Session A/i }).getAttribute("aria-disabled")).toBeNull(),
    );
    const settled = screen.getByRole("option", { name: /Session A/i });
    expect(settled.getAttribute("data-refresh-state")).toBeNull();

    if (activation === "Enter") await user.keyboard("{Enter}");
    else await user.click(settled);

    await waitFor(() => expect(window.location.pathname).toBe("/s/local%3Any1"));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    expect(window.history.length).toBe(historyLength + 1);
  },
);

test("a failed needs-you page is refused in place", () => {
  setNeedsYouRows(needsYouRows());
  updateNeedsYouPage(0, { stale: true, loading: false, error: new Error("refresh failed") });
  render(
    <NeedsYouProvider>
      <CommandPalette />
    </NeedsYouProvider>,
  );
  act(() => openPalette());
  const refused = screen.getByRole("option", { name: /Session A/i });

  expect(refused.getAttribute("aria-disabled")).toBe("true");
  expect(refused.getAttribute("data-refresh-state")).toBe("failed");

  fireEvent.click(refused);
  expect(paletteStore.getState().open).toBe(true);
  expect(window.location.pathname).toBe("/");
});

test("a page that turns stale before the next paint still refuses activation", () => {
  setNeedsYouRows(needsYouRows());
  render(
    <NeedsYouProvider>
      <CommandPalette />
    </NeedsYouProvider>,
  );
  act(() => openPalette());
  const row = screen.getByRole("option", { name: /Session A/i });
  expect(row.getAttribute("aria-disabled")).toBeNull();

  // Keep the page change and the click in one synchronous act: React flushes
  // act work only when the outer scope exits, so the click still runs the
  // handler from the pre-update render and must be refused by the live
  // controller snapshot read.
  act(() => {
    updateNeedsYouPage(0, { stale: true, loading: true });
    fireEvent.click(row);
  });

  expect(paletteStore.getState().open).toBe(true);
  expect(window.location.pathname).toBe("/");
});

test("a newer route wins over a needs-you selection deferred until the real modal closes", async () => {
  setNeedsYouRows(needsYouRows());
  render(
    <NeedsYouProvider>
      <CommandPalette />
    </NeedsYouProvider>,
  );
  await act(async () => {
    openPalette();
    await Promise.resolve();
  });
  const selected = screen.getByRole("option", { name: /Session A/i });
  expect(selected.getAttribute("data-kind")).toBe("needsYou");
  expect(selected.getAttribute("data-ref")).toBe("local:ny1");
  const historyLength = window.history.length;

  act(() => {
    fireEvent.click(selected);
    navigate("/settings");
  });
  await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
  await waitFor(() => expect(window.location.pathname).toBe("/settings"));
  expect(window.location.pathname).toBe("/settings");
  expect(window.history.length).toBe(historyLength + 1);
});

test("an explicitly captured needs-you ref is rejected when its authoritative page turns stale before modal close", async () => {
  setNeedsYouRows(needsYouRows());
  render(
    <NeedsYouProvider>
      <CommandPalette />
    </NeedsYouProvider>,
  );
  await act(async () => {
    openPalette();
    await Promise.resolve();
  });
  const selected = screen.getByRole("option", { name: /Session A/i });
  const selectedRef = selected.getAttribute("data-ref");
  expect(selectedRef).toBe("local:ny1");
  const historyLength = window.history.length;

  act(() => {
    fireEvent.click(selected);
    const resourceKey = keyID({ kind: "section", section: "needs_you", offset: 0, limit: 50 });
    const resource = navigationStore.getState().resources.get(resourceKey);
    if (!resource) throw new Error("needs-you selection page missing");
    navigationStore.setState({
      resources: new Map(navigationStore.getState().resources).set(resourceKey, { ...resource, stale: true }),
    });
  });

  await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
  expect(window.location.pathname).toBe("/");
  expect(window.history.length).toBe(historyLength);
});

test("a deferred needs-you selection does not survive a later palette activation", async () => {
  setNeedsYouRows(needsYouRows());
  render(
    <NeedsYouProvider>
      <CommandPalette />
    </NeedsYouProvider>,
  );
  await act(async () => {
    openPalette();
    await Promise.resolve();
  });
  const selected = screen.getByRole("option", { name: /Session A/i });
  const historyLength = window.history.length;

  act(() => {
    fireEvent.click(selected);
    openPalette();
  });
  act(() => closePalette());

  await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
  await act(async () => {
    await Promise.resolve();
  });
  expect(window.location.pathname).toBe("/");
  expect(window.history.length).toBe(historyLength);
});

let setOtherModalOpen: (open: boolean) => void = () => {};
function OtherModalHost() {
  const [otherOpen, setOtherOpen] = useState(false);
  setOtherModalOpen = setOtherOpen;
  return (
    <Dialog open={otherOpen} onClose={() => setOtherOpen(false)} title="Other modal">
      other
    </Dialog>
  );
}

// React 18 attaches at the app root container, so this document-level bubble
// listener runs after the palette's click handler and mounts the later modal
// before the accepted controller's MutationObserver microtask sees the close.
function openOtherModalAfterClick(): void {
  const openLater = () => {
    document.removeEventListener("click", openLater);
    setOtherModalOpen(true);
  };
  document.addEventListener("click", openLater);
}

// The whole-shell review reported that a pending deferred selection might
// survive a host transition. A host switch replaces host-scoped panes, which
// is a workspace write; the deferral already cancels on any such write.
test("a deferred needs-you selection does not survive a host-transition workspace rewrite", async () => {
  setNeedsYouRows(needsYouRows());
  focusSession("ref_source");
  render(
    <NeedsYouProvider>
      <CommandPalette />
      <OtherModalHost />
    </NeedsYouProvider>,
  );
  act(() => setOtherModalOpen(true));
  await act(async () => {
    await Promise.resolve();
  });
  await act(async () => {
    openPalette();
    await Promise.resolve();
  });
  const historyLength = window.history.length;
  const selected = screen.getByRole("option", { name: /Session A/i });

  act(() => {
    fireEvent.click(selected);
    // Same workspace owner, new host-scoped panes: a host transition's write,
    // not a viewport variant switch.
    workspaceStore.setState({
      panes: [
        {
          id: "pane_host_switch",
          type: "session",
          params: { ref: "remote:after-host-switch" },
          slot: "main",
        },
      ],
      focusedPaneId: "pane_host_switch",
    });
  });
  await act(async () => {
    await Promise.resolve();
  });
  expect(screen.getByRole("dialog", { name: "Other modal" })).toBeTruthy();
  expect(screen.queryByRole("dialog", { name: "Command palette" })).toBeNull();

  act(() => setOtherModalOpen(false));
  await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
  await act(async () => {
    await Promise.resolve();
  });
  expect(window.location.pathname).toBe("/");
  expect(window.history.length).toBe(historyLength);
  expect(currentAttentionEntryToken()).toBeNull();
  expect(workspaceStore.getState().mainPane()?.params).toMatchObject({ ref: "remote:after-host-switch" });
});

test("the next-needs-you command defers through the same workspace cancellation", async () => {
  setNeedsYouRows(needsYouRows());
  focusSession("ref_source");
  render(
    <NeedsYouProvider>
      <CommandPalette />
      <OtherModalHost />
    </NeedsYouProvider>,
  );
  act(() => setOtherModalOpen(true));
  await act(async () => {
    await Promise.resolve();
  });
  await act(async () => {
    openPalette("/next-needs-you");
    await Promise.resolve();
  });
  const historyLength = window.history.length;

  // The command runs behind the pre-existing dialog, exactly like the row.
  act(() => {
    fireEvent.keyDown(screen.getByRole("combobox", { name: "Command palette" }), { key: "Enter" });
  });
  await act(async () => {
    await Promise.resolve();
  });
  expect(screen.queryByRole("dialog", { name: "Command palette" })).toBeNull();
  expect(screen.getByRole("dialog", { name: "Other modal" })).toBeTruthy();
  expect(window.location.pathname).toBe("/");

  act(() => {
    workspaceStore.setState({
      panes: [
        {
          id: "pane_host_switch",
          type: "session",
          params: { ref: "remote:after-host-switch" },
          slot: "main",
        },
      ],
      focusedPaneId: "pane_host_switch",
    });
  });
  act(() => setOtherModalOpen(false));
  await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
  await act(async () => {
    await Promise.resolve();
  });
  expect(window.location.pathname).toBe("/");
  expect(window.history.length).toBe(historyLength);
  expect(currentAttentionEntryToken()).toBeNull();
});

test("a deferred needs-you selection does not survive a later unrelated modal", async () => {
  setNeedsYouRows(needsYouRows());
  render(
    <NeedsYouProvider>
      <CommandPalette />
      <OtherModalHost />
    </NeedsYouProvider>,
  );
  await act(async () => {
    openPalette();
    await Promise.resolve();
  });
  const selected = screen.getByRole("option", { name: /Session A/i });
  const historyLength = window.history.length;

  act(() => {
    openOtherModalAfterClick();
    fireEvent.click(selected);
  });
  // Let the accepted controller observe the palette close while the later
  // modal is still mounted.
  await act(async () => {
    await Promise.resolve();
  });
  expect(screen.getByRole("dialog", { name: "Other modal" })).toBeTruthy();
  expect(screen.queryByRole("dialog", { name: "Command palette" })).toBeNull();

  act(() => setOtherModalOpen(false));
  await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
  await act(async () => {
    await Promise.resolve();
  });
  expect(window.location.pathname).toBe("/");
  expect(window.history.length).toBe(historyLength);
});

test("a needs-you selection made from inside an open dialog survives until that dialog closes", async () => {
  setNeedsYouRows(needsYouRows());
  focusSession("ref_source");
  render(
    <NeedsYouProvider>
      <CommandPalette />
      <OtherModalHost />
    </NeedsYouProvider>,
  );
  // The user is already inside a dialog when the palette-open chord fires.
  act(() => setOtherModalOpen(true));
  await act(async () => {
    await Promise.resolve();
  });
  expect(screen.getByRole("dialog", { name: "Other modal" })).toBeTruthy();
  await act(async () => {
    openPalette();
    await Promise.resolve();
  });
  const historyLength = window.history.length;

  act(() => {
    fireEvent.click(screen.getByRole("option", { name: /Session A/i }));
  });
  // The palette is gone, but the pre-existing dialog is still up: the selection
  // is legitimately deferred until that dialog closes.
  await act(async () => {
    await Promise.resolve();
  });
  expect(screen.getByRole("dialog", { name: "Other modal" })).toBeTruthy();
  expect(screen.queryByRole("dialog", { name: "Command palette" })).toBeNull();
  expect(window.location.pathname).toBe("/");
  expect(window.history.length).toBe(historyLength);

  act(() => setOtherModalOpen(false));
  await waitFor(() => expect(window.location.pathname).toBe("/s/local%3Any1"));
  expect(window.history.length).toBe(historyLength + 1);
  expect(currentAttentionEntryToken()).not.toBeNull();
});

test("a modal that opens and closes while a selection is pending cancels it without a later resurrection", async () => {
  setNeedsYouRows(needsYouRows());
  render(
    <NeedsYouProvider>
      <CommandPalette />
    </NeedsYouProvider>,
  );
  await act(async () => {
    openPalette();
    await Promise.resolve();
  });
  const historyLength = window.history.length;
  const transient = document.createElement("div");
  transient.setAttribute("role", "dialog");
  transient.setAttribute("aria-modal", "true");

  act(() => {
    fireEvent.click(screen.getByRole("option", { name: /Session A/i }));
    // The later modal opens and closes before the controller's observer runs.
    document.body.append(transient);
    transient.remove();
  });
  await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
  await act(async () => {
    await Promise.resolve();
  });
  expect(window.location.pathname).toBe("/");
  expect(window.history.length).toBe(historyLength);

  // A later unrelated controller emission must not fire the cancelled intent.
  act(() => {
    const key = { kind: "section", section: "needs_you", offset: 0, limit: 50 } as const;
    const resource = navigationStore.getState().resources.get(keyID(key));
    if (!resource) throw new Error("needs-you selection page missing");
    navigationStore.setState({
      resources: new Map(navigationStore.getState().resources).set(keyID(key), { ...resource, loading: true }),
    });
  });
  await act(async () => {
    await Promise.resolve();
  });
  expect(window.location.pathname).toBe("/");
  expect(window.history.length).toBe(historyLength);
});

test("an aria-modal that flips true and back while a selection is pending cancels it", async () => {
  setNeedsYouRows(needsYouRows());
  focusSession("ref_source");
  render(
    <NeedsYouProvider>
      <CommandPalette />
      <OtherModalHost />
    </NeedsYouProvider>,
  );
  act(() => setOtherModalOpen(true));
  await act(async () => {
    await Promise.resolve();
  });
  await act(async () => {
    openPalette();
    await Promise.resolve();
  });
  const historyLength = window.history.length;
  const flip = document.createElement("div");
  document.body.append(flip);

  try {
    act(() => {
      fireEvent.click(screen.getByRole("option", { name: /Session A/i }));
      // The newer dialog flips aria-modal on and back in place. By the time the
      // controller's observer runs the element reads "false", and the older
      // dialog is what still blocks the selection, so only the counter can
      // record that a newer modal intent came and went.
      flip.setAttribute("aria-modal", "true");
      flip.setAttribute("aria-modal", "false");
    });
    await act(async () => {
      await Promise.resolve();
    });
    expect(screen.getByRole("dialog", { name: "Other modal" })).toBeTruthy();
    expect(window.location.pathname).toBe("/");
    expect(window.history.length).toBe(historyLength);

    // The older dialog's close must not run the superseded selection.
    act(() => setOtherModalOpen(false));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    await act(async () => {
      await Promise.resolve();
    });
    expect(window.location.pathname).toBe("/");
    expect(window.history.length).toBe(historyLength);
    expect(currentAttentionEntryToken()).toBeNull();
  } finally {
    flip.remove();
  }
});

test("a deliberate needs-you selection still opens after the superseding modal closes", async () => {
  setNeedsYouRows(needsYouRows());
  focusSession("ref_source");
  render(
    <NeedsYouProvider>
      <CommandPalette />
      <OtherModalHost />
    </NeedsYouProvider>,
  );
  await act(async () => {
    openPalette();
    await Promise.resolve();
  });
  const historyLength = window.history.length;

  act(() => {
    openOtherModalAfterClick();
    fireEvent.click(screen.getByRole("option", { name: /Session A/i }));
  });
  await act(async () => {
    await Promise.resolve();
  });
  act(() => setOtherModalOpen(false));
  await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
  expect(window.location.pathname).toBe("/");
  expect(window.history.length).toBe(historyLength);

  act(() => openPalette());
  await act(async () => {
    fireEvent.click(screen.getByRole("option", { name: /Session B/i }));
  });
  await waitFor(() => expect(window.location.pathname).toBe("/s/local%3Any2"));
  expect(window.history.length).toBe(historyLength + 1);
  expect(currentAttentionEntryToken()).not.toBeNull();
});

test("the empty-query view lists Commands when there are no needs-you sessions", () => {
  setNeedsYouRows(null);
  render(
    <NeedsYouProvider>
      <CommandPalette />
    </NeedsYouProvider>,
  );
  act(() => openPalette());

  expect(paletteSection("commands")).not.toBeNull();
  expect(screen.getAllByRole("option").length).toBeGreaterThan(0);
});

test("Enter on the empty-query Commands list runs the highlighted command", async () => {
  const user = userEvent.setup();
  setNeedsYouRows(null);
  render(
    <NeedsYouProvider>
      <CommandPalette />
    </NeedsYouProvider>,
  );
  act(() => openPalette());
  await user.keyboard("{Enter}");
  await waitFor(() => expect(window.location.pathname).toBe("/new"));
});

test("an arrow-picked command runs even without an exact name match", async () => {
  const user = userEvent.setup();
  setNeedsYouRows(null);
  render(
    <NeedsYouProvider>
      <CommandPalette />
    </NeedsYouProvider>,
  );
  act(() => openPalette());
  await user.keyboard("{ArrowDown}{ArrowDown}{Enter}");
  await waitFor(() => expect(window.location.pathname).toBe("/settings"));
});

test("typing a new query resets the highlight after an arrow pick", async () => {
  const user = userEvent.setup();
  setNeedsYouRows(null);
  render(
    <NeedsYouProvider>
      <CommandPalette />
    </NeedsYouProvider>,
  );
  act(() => openPalette());
  await user.keyboard("{ArrowDown}{ArrowDown}");
  const input = screen.getByRole("combobox");
  expect(input.getAttribute("aria-activedescendant")).toBe("palette-row-2");
  await user.type(input, "s");
  await waitFor(() => expect(input.getAttribute("aria-activedescendant")).toBeNull());
});

test("ArrowUp from an unhighlighted list lands on the last row", async () => {
  const user = userEvent.setup();
  setNeedsYouRows(null);
  scriptSearch({ live: [], past: [] });
  render(
    <NeedsYouProvider>
      <CommandPalette />
    </NeedsYouProvider>,
  );
  act(() => openPalette());
  const input = screen.getByRole("combobox");
  await user.type(input, "s");
  await waitFor(() => expect(input.getAttribute("aria-activedescendant")).toBeNull());
  const last = screen.getAllByRole("option").length - 1;
  await user.keyboard("{ArrowUp}");
  expect(input.getAttribute("aria-activedescendant")).toBe(`palette-row-${last}`);
});

test("late needs-you rows take the default selection from the Command list", async () => {
  setNeedsYouRows(null);
  render(
    <NeedsYouProvider>
      <CommandPalette />
    </NeedsYouProvider>,
  );
  act(() => openPalette());
  const input = screen.getByRole("combobox");
  expect(input.getAttribute("aria-activedescendant")).toBe("palette-row-0");

  act(() => setNeedsYouRows(needsYouRows()));
  await waitFor(() => expect(screen.getByRole("option", { name: /Session A/i })).toBeTruthy());
  expect(input.getAttribute("aria-activedescendant")).toBe("palette-row-0");
});

test("search mode keeps the side-effecting upgrade command behind the slash prefix", () => {
  setNeedsYouRows(null);
  render(
    <NeedsYouProvider>
      <CommandPalette />
    </NeedsYouProvider>,
  );
  act(() => openPalette());
  expect(screen.queryByRole("option", { name: /Upgrade Evener/ })).toBeNull();
});

// The manifest count refreshes on its own schedule, so a settled empty page
// must end demand even while the manifest still reports rows (#4958's
// zero-row path asked from the count alone).
test("the empty-query view does not demand a page once a settled page owns completion", async () => {
  setNeedsYouRows([]);
  navigationStore.setState({
    manifest: {
      key: { kind: "manifest" },
      data: manifest({
        sections: { live: { count: 0 }, needs_you: { count: 3 }, pin_sections: { count: 0 } },
      }),
      loadedRevision: 1,
      targetRevision: null,
      forceToken: 0,
      etag: "etag",
      loading: false,
      stale: false,
      error: null,
      generationID: "generation_test",
    },
  });
  const loadSection = vi.fn();
  navigationStore.setState({ loadSection });
  render(
    <NeedsYouProvider>
      <CommandPalette />
    </NeedsYouProvider>,
  );
  await act(async () => {
    openPalette();
    await Promise.resolve();
  });
  expect(loadSection).not.toHaveBeenCalled();
});

// --- mode machine ---

test("opening seeded with '/' lands in command-filter mode and lists commands", () => {
  render(
    <NeedsYouProvider>
      <CommandPalette />
    </NeedsYouProvider>,
  );
  act(() => openPalette("/"));
  expect(screen.getByRole("option", { name: /New session/ })).toBeTruthy();
  expect(screen.getByRole("option", { name: /Open settings/ })).toBeTruthy();
});

test("a '/set' filter narrows to matching commands and drops non-matches", () => {
  render(
    <NeedsYouProvider>
      <CommandPalette />
    </NeedsYouProvider>,
  );
  act(() => openPalette("/set"));
  expect(screen.getByRole("option", { name: /Open settings/ })).toBeTruthy();
  expect(screen.queryByRole("option", { name: /New session/ })).toBeNull();
});

test("an async catalog refresh rerenders the open session palette - a newly-loaded plugin command now surfaces the handoff row", async () => {
  const fake = new FakeClient();
  fake.on("evener/command/list", async () => {
    await Promise.resolve();
    return { commands: [{ name: "review", pluginName: "p", source: "plugin" }] };
  });
  connectionStore.setState({ client: fake as never });
  focusSession("ref_a", { diagnostics: { plugins: [{ name: "p" }] } });
  render(
    <NeedsYouProvider>
      <CommandPalette />
    </NeedsYouProvider>,
  );

  act(() => openPalette("/review"));

  await waitFor(() => expect(screen.getByRole("option", { name: /Continue in the composer/ })).toBeTruthy());
});

test("the palette scopes catalog commands to active diagnostics without mutating the global catalog", async () => {
  const user = userEvent.setup();
  useCommandCatalog.setState({
    commands: [
      { name: "review", pluginName: "enabled", source: "plugin" },
      { name: "secret", pluginName: "excluded", source: "plugin" },
      { name: "whoami", source: "user" },
    ],
  });
  focusSession("ref_a", { diagnostics: { plugins: [{ name: "enabled" }] } });
  render(
    <NeedsYouProvider>
      <CommandPalette />
    </NeedsYouProvider>,
  );

  act(() => openPalette("/review"));
  expect(screen.getByRole("option", { name: /Continue in the composer/ })).toBeTruthy();

  await user.clear(screen.getByRole("combobox"));
  await user.type(screen.getByRole("combobox"), "/secret");
  expect(screen.queryByRole("option", { name: /Continue in the composer/ })).toBeNull();

  await user.clear(screen.getByRole("combobox"));
  await user.type(screen.getByRole("combobox"), "/whoami");
  expect(screen.getByRole("option", { name: /Continue in the composer/ })).toBeTruthy();

  act(() => {
    threadsStore.setState({
      threads: new Map([["ref_a", testModel({ ref: "ref_a" })]]),
    });
  });
  await waitFor(() => expect(screen.getByRole("option", { name: /Continue in the composer/ })).toBeTruthy());
  await user.clear(screen.getByRole("combobox"));
  await user.type(screen.getByRole("combobox"), "/review");
  expect(screen.queryByRole("option", { name: /Continue in the composer/ })).toBeNull();
  await user.clear(screen.getByRole("combobox"));
  await user.type(screen.getByRole("combobox"), "/whoami");
  expect(screen.getByRole("option", { name: /Continue in the composer/ })).toBeTruthy();
  expect(useCommandCatalog.getState().commands.map((command) => command.name)).toEqual(["review", "secret", "whoami"]);
});

test("selecting a free-arg APP-GLOBAL command enters args mode with a pill and placeholder, and Esc backs out (does not close)", async () => {
  const user = userEvent.setup();
  render(
    <NeedsYouProvider>
      <CommandPalette />
    </NeedsYouProvider>,
  );
  act(() => openPalette("/spawn"));
  const filterPlaceholder = screen.getByRole("combobox").getAttribute("placeholder");
  await user.click(screen.getByRole("option", { name: /Start with prompt/ }));

  // Args mode shows the command pill (with its back control), and the input
  // placeholder switches to the command's own argument prompt.
  expect(screen.getByRole("button", { name: "back to command list" })).toBeTruthy();
  expect(screen.getByRole("combobox").getAttribute("placeholder")).not.toBe(filterPlaceholder);

  await user.keyboard("{Escape}");
  // Backed out to command-filter, dialog still open (Esc did not close it).
  expect(screen.getByRole("dialog")).toBeTruthy();
  expect(screen.queryByRole("button", { name: "back to command list" })).toBeNull();
  expect(screen.getByRole("option", { name: /Start with prompt/ })).toBeTruthy();
});

// The args-mode pill is the shared Chip, and its back control is that Chip's
// remove slot, not a local button: the chip carries chip.module.css's base and
// accent classes, and the remove control carries the chip's own remove class.
// Its glyph is an SVG rather than the "×" text character.
test("the args-mode back control is the shared Chip remove control and returns to the command list", async () => {
  const user = userEvent.setup();
  render(
    <NeedsYouProvider>
      <CommandPalette />
    </NeedsYouProvider>,
  );
  act(() => openPalette("/spawn"));
  await user.click(screen.getByRole("option", { name: /Start with prompt/ }));

  const back = screen.getByRole("button", { name: "back to command list" });
  expect(back.className.split(" ")).toContain(chipStyles.remove);
  const chip = back.parentElement;
  expect(chip?.className.split(" ")).toContain(chipStyles.chip);
  expect(chip?.className.split(" ")).toContain(chipStyles.accent);
  expect(back.querySelector("svg")).not.toBeNull();
  expect(back.textContent).toBe("");

  await user.click(back);
  // Backed out to command-filter, dialog still open and the input focused.
  expect(screen.queryByRole("button", { name: "back to command list" })).toBeNull();
  expect(screen.getByRole("option", { name: /Start with prompt/ })).toBeTruthy();
  expect(document.activeElement).toBe(screen.getByRole("combobox"));
});

// --- execution & error surfacing ---

test("running a navigation command closes the palette and navigates", async () => {
  const user = userEvent.setup();
  render(
    <NeedsYouProvider>
      <CommandPalette />
    </NeedsYouProvider>,
  );
  act(() => openPalette("/new"));
  await user.click(screen.getByRole("option", { name: /New session/ }));
  expect(window.location.pathname).toBe("/new");
  expect(screen.queryByRole("dialog")).toBeNull();
});

// --- session-scoped commands: delisted, handed off to the composer
// (2026-08-14 decision: "the palette is where you go; the composer is where
// you act on this session") ---
//
// The palette itself is now capability-agnostic for these - it only ever
// detects a NAME prefix match, never touches ThreadCapabilities, and never
// makes a wire call for one. Whether a specific built-in can actually run
// (an ended session, a false capability flag, no active turn) is entirely
// the composer's own concern now - see builtinCommand.test.ts's own coverage
// of that (runBuiltinCommand's unavailableReason / blocked-sentinel cases).

test("a session-scoped built-in (/interrupt) is never listed as a runnable command row - only the ONE handoff row", async () => {
  const fake = new FakeClient("ready");
  connectionStore.getState().connect(fake);
  focusSession("ref_a", { status: { type: "idle" }, activeTurnId: undefined });
  render(
    <NeedsYouProvider>
      <CommandPalette />
    </NeedsYouProvider>,
  );
  await act(async () => openPalette("/interrupt"));

  expect(screen.queryByRole("option", { name: /Interrupt agent/ })).toBeNull();
  expect(screen.getByRole("option", { name: /Continue in the composer/ })).toBeTruthy();
  expect(fake.calls.some((c) => c.method === "turn/interrupt")).toBe(false);
});

test("with a focused session, activating the handoff row inserts the typed text into that session's composer and closes", async () => {
  const user = userEvent.setup();
  focusSession("ref_a", { diagnostics: { plugins: [{ name: "p" }] } });
  render(
    <NeedsYouProvider>
      <CommandPalette />
    </NeedsYouProvider>,
  );
  act(() => openPalette("/interrupt"));

  await user.click(screen.getByRole("option", { name: /Continue in the composer/ }));

  const { result: insert } = renderHook(() => useQuoteInsertRequest("ref_a"));
  expect(insert.current?.text).toBe("/interrupt ");
  expect(insert.current?.placement).toBe("prefix");
  const { result: focus } = renderHook(() => useComposerFocusRequest("ref_a"));
  expect(focus.current).not.toBeUndefined();
  expect(screen.queryByRole("dialog")).toBeNull();
});

test("with NO focused session, the handoff row explains that instead and Enter shows an inline error, not an insert", async () => {
  const user = userEvent.setup();
  render(
    <NeedsYouProvider>
      <CommandPalette />
    </NeedsYouProvider>,
  );
  act(() => openPalette("/interrupt"));

  const row = screen.getByRole("option", { name: /Focus a session to run this command/ });
  expect(row.getAttribute("aria-disabled")).toBe("true");

  await user.keyboard("{Enter}");

  expect(screen.getByRole("alert")).toBeTruthy();
  expect(screen.getByRole("dialog")).toBeTruthy(); // stays open, same as any other blocked action
});

test("the handoff row appears for /model even on an ended session with false capability flags - the palette does not gate on either", () => {
  focusSession("ref_a", {
    status: { type: "ended" },
    capabilities: { ...CAPS, steer: false, interrupt: false, queue: false },
  });
  render(
    <NeedsYouProvider>
      <CommandPalette />
    </NeedsYouProvider>,
  );
  act(() => openPalette("/model"));

  expect(screen.queryByRole("option", { name: /Switch model/ })).toBeNull();
  expect(screen.getByRole("option", { name: /Continue in the composer/ })).toBeTruthy();
});

test("a failed auto-resume is attributed to the session, not blamed on the command", () => {
  // The hub returns the spawner's own raw text under evenerErrorInfo hubLaunch
  // when the resume behind a cold-session mutation fails; unprefixed it reads
  // as the command having failed, so the palette frames it and keeps the
  // spawner's text inside.
  const raw = "fork/exec evener: no such file";
  const launchFailure = commandErrorMessage(new WireError(raw, -32014, { evenerErrorInfo: "hubLaunch" }));
  expect(launchFailure).not.toBe(raw);
  expect(launchFailure).toContain(raw);
  // Every other rejection is passed through untouched.
  expect(commandErrorMessage(new WireError("turn t1 is active", -32013, { evenerErrorInfo: "conflict" }))).toBe(
    "turn t1 is active",
  );
});

// UX fix: HELP_ROWS was stale, hand-rolled, and mono-typeface (the design
// bar bans mono for chrome labels). It's now {keys, desc}[] rendered through
// the shared KeyHint widget (Mod resolves to the reviewing platform's own
// symbol), covering every real chord across the app - not just the
// palette's own - including ones the old table never had at all (Mod+I,
// Mod+J, Mod+', ask dock's Mod+Enter and arrow-key navigation) and the
// composer's Enter/Shift+Enter/Mod+Enter, checked against Composer.tsx's
// actual keydown routing (handleKeyDown). The descriptions are copy, reviewed
// in the diff; these tests pin which chords the legend teaches.
async function openHelpFromCommand(user: ReturnType<typeof userEvent.setup>) {
  render(
    <NeedsYouProvider>
      <CommandPalette />
    </NeedsYouProvider>,
  );
  act(() => openPalette("/help"));
  await user.click(screen.getByRole("option", { name: /Show keyboard shortcuts/ }));
}

// The registry is shared by every test in the file.
function rebindForTest(action: string, chord: string | null) {
  rebindAction(keybindingsRegistry, action, chord);
  onTestFinished(() => restoreDefaultBinding(keybindingsRegistry, action));
}

function chordCount(keys: string[]): number {
  return helpChords().filter((chord) => chord === chordLabel(keys)).length;
}

test("/help renders through KeyHint, with the platform's own Mod glyph", async () => {
  const user = userEvent.setup();
  vi.spyOn(navigator, "platform", "get").mockReturnValue("Win32");
  await openHelpFromCommand(user);

  expect(paletteSection("help")).not.toBeNull();
  // KeyHint's own bordered form: one <kbd> per key, not a hand-rolled string.
  expect(helpChords()).toContain("Ctrl+K");
});

test("/help pairs each chord with its action as a term and its definition", async () => {
  const user = userEvent.setup();
  render(
    <NeedsYouProvider>
      <CommandPalette />
    </NeedsYouProvider>,
  );
  act(() => openPalette("/help"));
  await user.click(screen.getByRole("option", { name: /Show keyboard shortcuts/ }));

  const terms = screen.getAllByRole("term");
  expect(terms.length).toBeGreaterThan(0);
  expect(screen.getAllByRole("definition")).toHaveLength(terms.length);
  for (const term of terms) expect(term.querySelector("kbd")).not.toBeNull();
});

test("/help shows a rebound app-global chord and drops an unbound one", async () => {
  const user = userEvent.setup();
  await openHelpFromCommand(user);
  expect(chordCount(["Mod", "I"])).toBe(1);
  expect(chordCount(["Mod", "J"])).toBe(1);

  act(() => {
    rebindForTest(ACTIONS.composerFocus, "Control+Shift+Y");
    rebindForTest(ACTIONS.nextNeedsYou, null);
  });

  expect(helpChords()).toContain("Ctrl+Shift+Y");
  expect(chordCount(["Mod", "I"])).toBe(0);
  expect(chordCount(["Mod", "J"])).toBe(0);
});

test("/help keeps the press boundaries of a multi-press rebinding", async () => {
  const user = userEvent.setup();
  await openHelpFromCommand(user);

  act(() => rebindForTest(ACTIONS.composerFocus, "Control+Y Control+W"));

  const term = screen.getAllByRole("term").find((el) => el.textContent === "Ctrl+Y");
  if (term === undefined) throw new Error("first press is not the term");
  const definition = term.nextElementSibling;
  // The second press is its own keycap group, not run on to the first with "+".
  expect(definition?.querySelectorAll("kbd")).toHaveLength(2);
  expect(chordCount(["Ctrl", "Y", "Ctrl", "W"])).toBe(0);
});

test("/help updates a sequence with repeated presses when it is rebound live", async () => {
  const user = userEvent.setup();
  await openHelpFromCommand(user);

  act(() => rebindForTest(ACTIONS.composerFocus, "Control+Y Control+W Control+W"));
  act(() => rebindAction(keybindingsRegistry, ACTIONS.composerFocus, "Control+Y Control+W Control+X"));

  const term = screen.getAllByRole("term").find((el) => el.textContent === "Ctrl+Y");
  if (term === undefined) throw new Error("first press is not the term");
  const pressed = [...(term.nextElementSibling?.querySelectorAll("kbd") ?? [])].map((kbd) => kbd.textContent);
  expect(pressed).toEqual(["Ctrl", "W", "Ctrl", "X"]);
});

test("/help lists the UX-fix chords the old table never had", async () => {
  const user = userEvent.setup();
  await openHelpFromCommand(user);

  for (const keys of [["Mod", "B"], ["Mod", "I"], ["Mod", "J"], ["Mod", "'"], ["←"], ["→"]]) {
    expect(chordCount(keys), keys.join("+")).toBe(1);
  }
});

// Composer.tsx's own handleKeyDown: plain Enter (or Mod+Enter, always)
// submits (send, or queue when the agent is mid-turn); Shift+Enter only
// steers when Enter-to-send is OFF (with it on, Shift+Enter is a literal
// newline). The palette's own search-result rows use the same three chords
// (open, open in a new tab, jump to a turn), so each appears once for the
// palette and once for the composer - and Mod+Enter a third time for the ask
// dock's answer/approve (ask dock questions and sandbox approvals).
test("/help lists Enter, Shift+Enter, and Mod+Enter for the composer and Mod+Enter for the ask dock", async () => {
  const user = userEvent.setup();
  await openHelpFromCommand(user);

  expect(chordCount(["Enter"])).toBe(2);
  expect(chordCount(["Shift", "Enter"])).toBe(2);
  expect(chordCount(["Mod", "Enter"])).toBe(3);
});

// "/" on an empty composer opens the composer's own INLINE slash-command menu
// (Composer.tsx's own handleKeyDown), and "/" in the palette filters
// app-global commands, handing a session command off to the composer
// (2026-08-14). The legend teaches both, so a user hunting for /goal or
// /model in the palette's "/" filter learns why it isn't there.
test("/help lists '/' for both the palette's command filter and the composer's inline menu", async () => {
  const user = userEvent.setup();
  await openHelpFromCommand(user);

  expect(chordCount(["/"])).toBe(2);
});

test("the help panel is inert: ArrowDown+Enter never fires a hidden registry command (§2.8)", async () => {
  const user = userEvent.setup();
  render(
    <NeedsYouProvider>
      <CommandPalette />
    </NeedsYouProvider>,
  );
  // No session focused -> command-filter with the empty "/" filter lists the
  // global commands. Showing help must not leave that list navigable
  // underneath, or ArrowDown+Enter fires a hidden one invisibly (with no
  // client it blocks, surfacing the error strip).
  act(() => openPalette("/"));
  await user.click(screen.getByRole("option", { name: /Show keyboard shortcuts/ }));
  await user.keyboard("{ArrowDown}{Enter}");
  expect(screen.queryByRole("alert")).toBeNull();
  expect(paletteSection("help")).not.toBeNull();
});

test("typing after /help leaves the help panel and returns to a real command list (§2.8)", async () => {
  const user = userEvent.setup();
  render(
    <NeedsYouProvider>
      <CommandPalette />
    </NeedsYouProvider>,
  );
  act(() => openPalette("/"));
  await user.click(screen.getByRole("option", { name: /Show keyboard shortcuts/ }));
  await user.type(screen.getByRole("combobox"), "settings");
  expect(paletteSection("help")).toBeNull();
  expect(screen.getByRole("option", { name: /Open settings/ })).toBeTruthy();
});

test("a plain-word query finds an app-global command without a slash prefix", async () => {
  const user = userEvent.setup();
  scriptSearch({ live: [], past: [] });
  render(
    <NeedsYouProvider>
      <CommandPalette />
    </NeedsYouProvider>,
  );
  act(() => openPalette());
  await user.type(screen.getByRole("combobox"), "settings");
  expect(await screen.findByRole("option", { name: /Open settings/ })).toBeTruthy();

  await user.keyboard("{Enter}");
  await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
  expect(window.location.pathname).toBe("/settings");
});

// --- search mode ---

test("in-session search scans the focused ThreadModel's turns", async () => {
  const user = userEvent.setup();
  scriptSearch({ live: [], past: [] });
  focusSession("ref_a", {
    turns: [turn([item("i0", "nothing relevant")]), turn([item("i1", "please investigate the frobnitz")])],
  });

  render(
    <NeedsYouProvider>
      <CommandPalette />
    </NeedsYouProvider>,
  );
  act(() => openPalette());
  await user.type(screen.getByRole("combobox"), "frobnitz");

  await waitFor(() => expect(paletteSection("in-session")).not.toBeNull());
  const rows = paletteRowsOfKind("insession");
  expect(rows).toHaveLength(1);
  // The match sits in the second turn; the fixture text carries no digits.
  expect(rows[0]?.textContent).toContain("2");
});

test("In session rows react to a display config change mid-query", async () => {
  const user = userEvent.setup();
  scriptSearch({ live: [], past: [] });
  transcriptDisplayStore.getState().setLocal("desktop", makeTranscriptDisplayConfig({ kind: "preset", level: "chat" }));
  focusSession("ref_a", {
    turns: [turn([reasoningItem("think1", "hidden frobnitz plan")])],
  });

  render(
    <NeedsYouProvider>
      <CommandPalette />
    </NeedsYouProvider>,
  );
  act(() => openPalette());
  await user.type(screen.getByRole("combobox"), "frobnitz");
  expect(paletteRowsOfKind("insession")).toHaveLength(0);

  act(() =>
    transcriptDisplayStore
      .getState()
      .setLocal("desktop", makeTranscriptDisplayConfig({ kind: "preset", level: "intent" })),
  );
  await waitFor(() => expect(paletteRowsOfKind("insession")).toHaveLength(1));
});

test("In session rows react to a mermaid render change mid-query", async () => {
  const user = userEvent.setup();
  scriptSearch({ live: [], past: [] });
  const source = "flowchart TD\n  A --> hiddenDiagram";
  const reply = `The flow:\n\n\`\`\`mermaid\n${source}\n\`\`\`\n\nDone.`;
  focusSession("ref_a", {
    turns: [turn([item("drawn", reply)])],
  });

  render(
    <NeedsYouProvider>
      <CommandPalette />
    </NeedsYouProvider>,
  );
  act(() => openPalette());
  await user.type(screen.getByRole("combobox"), "hiddenDiagram");
  expect(paletteRowsOfKind("insession")).toHaveLength(0);

  act(() => noteMermaidRender(source, "error"));
  await waitFor(() => expect(paletteRowsOfKind("insession")).toHaveLength(1));
});

test("choosing a thought or action row in In session hands Find the words and the item", async () => {
  const user = userEvent.setup();
  scriptSearch({ live: [], past: [] });
  transcriptDisplayStore
    .getState()
    .setLocal("desktop", makeTranscriptDisplayConfig({ kind: "preset", level: "intent" }));
  focusSession("ref_a", {
    turns: [turn([reasoningItem("think1", "the frobnitz plan"), actionItem("call1", "grep for frobnitz")])],
  });

  render(
    <>
      <NeedsYouProvider>
        <CommandPalette />
      </NeedsYouProvider>
      <FindProbe />
    </>,
  );
  act(() => openPalette());
  await user.type(screen.getByRole("combobox"), "frobnitz");
  await waitFor(() => expect(paletteRowsOfKind("insession")).toHaveLength(2));

  await user.click(paletteRowsOfKind("insession")[0] as HTMLElement);
  await waitFor(() => expect(screen.getByTestId("find-request").getAttribute("data-item")).toBe("think1"));
  expect(screen.getByTestId("find-request").getAttribute("data-query")).toBe("frobnitz");

  act(() => openPalette());
  await user.type(screen.getByRole("combobox"), "frobnitz");
  await waitFor(() => expect(paletteRowsOfKind("insession")).toHaveLength(2));
  await user.click(paletteRowsOfKind("insession")[1] as HTMLElement);
  await waitFor(() => expect(screen.getByTestId("find-request").getAttribute("data-item")).toBe("call1"));
});

test("a quoted search offers the session's matching rows and hands Find the words without the quotes", async () => {
  const user = userEvent.setup();
  scriptSearch({ live: [], past: [] });
  focusSession("ref_a", { turns: [turn([item("msg1", "the search party met")])] });

  render(
    <>
      <NeedsYouProvider>
        <CommandPalette />
      </NeedsYouProvider>
      <FindProbe />
    </>,
  );
  act(() => openPalette());
  await user.type(screen.getByRole("combobox"), '"search party"');
  await waitFor(() => expect(paletteRowsOfKind("insession")).toHaveLength(1));

  await user.click(paletteRowsOfKind("insession")[0] as HTMLElement);
  await waitFor(() => expect(screen.getByTestId("find-request").getAttribute("data-query")).toBe("search party"));
  expect(screen.getByTestId("find-request").getAttribute("data-item")).toBe("msg1");
});

test("a quoted search hands the Find in session header action the words without the quotes", async () => {
  const user = userEvent.setup();
  scriptSearch({ live: [], past: [] });
  focusSession("ref_a", { turns: [turn([item("msg1", "the search party met")])] });
  const request = renderHook(() => useFindRequest("ref_a", "p1"));

  render(
    <NeedsYouProvider>
      <CommandPalette />
    </NeedsYouProvider>,
  );
  act(() => openPalette());
  await user.type(screen.getByRole("combobox"), '"search party"');
  await waitFor(() => expect(paletteRowsOfKind("insession")).toHaveLength(1));

  await user.click(screen.getByTestId("palette-open-find"));

  expect(screen.queryByRole("dialog")).toBeNull();
  expect(request.result.current).toMatchObject({ query: "search party", target: "p1" });
  expect(request.result.current?.itemId).toBeUndefined();
});

test("a Tools-preset call's own lines are offered In session and hand Find the call", async () => {
  const user = userEvent.setup();
  scriptSearch({ live: [], past: [] });
  transcriptDisplayStore
    .getState()
    .setLocal("desktop", makeTranscriptDisplayConfig({ kind: "preset", level: "tools" }));
  focusSession("ref_a", {
    turns: [turn([{ ...actionItem("call1", "grep for frobnitz"), output: "frobnitz log" }])],
  });

  render(
    <>
      <NeedsYouProvider>
        <CommandPalette />
      </NeedsYouProvider>
      <FindProbe />
    </>,
  );
  act(() => openPalette());
  await user.type(screen.getByRole("combobox"), "frobnitz");

  // At the tools level the call renders its intent line and its body, so both
  // are on screen and both are listed - each as its own snippet.
  await waitFor(() => expect(paletteRowsOfKind("insession")).toHaveLength(2));
  const snippets = paletteRowsOfKind("insession").map((row) => row.textContent);
  expect(snippets.some((text) => text?.includes("grep for frobnitz"))).toBe(true);
  expect(snippets.some((text) => text?.includes("frobnitz log"))).toBe(true);

  // Choosing either hands the session's Find the words and the call itself.
  await user.click(paletteRowsOfKind("insession")[0] as HTMLElement);
  await waitFor(() => expect(screen.getByTestId("find-request").getAttribute("data-item")).toBe("call1"));
  expect(screen.getByTestId("find-request").getAttribute("data-query")).toBe("frobnitz");
});

test("In session offers steers, human notes and memory refreshes, and hands one to Find", async () => {
  const user = userEvent.setup();
  scriptSearch({ live: [], past: [] });
  transcriptDisplayStore
    .getState()
    .setLocal("desktop", makeTranscriptDisplayConfig({ kind: "preset", level: "tools" }));
  focusSession("ref_a", {
    turns: [
      turn([
        { id: "steer1", turnId: "t1", type: "steering", text: "rethink the frobnitz", source: "user" },
        {
          id: "note1",
          turnId: "t1",
          type: "steering",
          text: "whiteboard: frobnitz plan",
          source: "user",
          steeringKind: "human-note",
        },
        {
          id: "mem1",
          turnId: "t1",
          type: "systemMessage",
          eventKind: "memory-context",
          text: "recorded text",
          raw: {
            memoryContext: { scope: "personal", state: "current", truncated: false, content: "- frobnitz index" },
          },
        },
        // The tasks surfaces own this one: it renders nothing, so it is no
        // result the palette may offer.
        { id: "task1", turnId: "t1", type: "steering", text: "frobnitz task", steeringKind: "task-list" },
      ]),
    ],
  });

  render(
    <>
      <NeedsYouProvider>
        <CommandPalette />
      </NeedsYouProvider>
      <FindProbe />
    </>,
  );
  act(() => openPalette());
  await user.type(screen.getByRole("combobox"), "frobnitz");
  await waitFor(() => expect(paletteRowsOfKind("insession")).toHaveLength(3));

  await user.click(paletteRowsOfKind("insession")[2] as HTMLElement);
  await waitFor(() => expect(screen.getByTestId("find-request").getAttribute("data-item")).toBe("mem1"));
  expect(screen.getByTestId("find-request").getAttribute("data-query")).toBe("frobnitz");
});

// FIX 2 (real-user report): a user hunting for the keyboard shortcut legend
// tried typing "?" in the palette (not "/help" or "/?" - a bare "?", the
// conventional "show me help" gesture) and, since "?" alone stays in search
// mode (mode.ts's computeMode only switches on a leading "/"), it searched
// live/past sessions for a literal "?" and found nothing. Typing "?" now
// opens the same help view HELP_ROWS renders for "/help", directly from
// search mode, with no "/" prefix required.
test('typing a bare "?" in search mode opens the keyboard-shortcuts help view', async () => {
  const user = userEvent.setup();
  render(
    <NeedsYouProvider>
      <CommandPalette />
    </NeedsYouProvider>,
  );
  act(() => openPalette());

  await user.type(screen.getByRole("combobox"), "?");

  expect(paletteSection("help")).not.toBeNull();
});

test('typing past a bare "?" leaves the help view and resumes filtering, same as after /help', async () => {
  const user = userEvent.setup();
  render(
    <NeedsYouProvider>
      <CommandPalette />
    </NeedsYouProvider>,
  );
  act(() => openPalette());
  await user.type(screen.getByRole("combobox"), "?");
  expect(paletteSection("help")).not.toBeNull();

  await user.type(screen.getByRole("combobox"), "x");

  expect(paletteSection("help")).toBeNull();
});

// --- remote search results ---

// Remote search waits out the palette's search debounce. Fake timers own that
// clock, and the stubbed `jest` global lets Testing Library's waitFor polls
// advance it, so the debounce costs a poll rather than real time.
describe("remote search results", () => {
  beforeEach(() => {
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout", "setInterval", "clearInterval"] });
    vi.stubGlobal("jest", { advanceTimersByTime: vi.advanceTimersByTime });
  });
  afterEach(() => {
    vi.useRealTimers();
  });

  test("search mode renders Live and Past sections from AppWire with highlighting", async () => {
    const user = userEvent.setup({ advanceTimers: vi.advanceTimersByTime });
    scriptSearch({
      live: [
        { id: "local:a", ref: "local:local:a", title: "frobnitz worker", project: "proj", state: "active", age: "now" },
      ],
      past: [{ id: "p1", ref: "local:p1", title: "old frobnitz run", project: "old", state: "ended", age: "2h" }],
    });

    render(
      <NeedsYouProvider>
        <CommandPalette />
      </NeedsYouProvider>,
    );
    act(() => openPalette());
    await user.type(screen.getByRole("combobox"), "frobnitz");

    await waitFor(() => expect(paletteSection("live")).not.toBeNull());
    expect(paletteSection("past")).not.toBeNull();
    expect(paletteRowsOfKind("past")).toHaveLength(1);
    const [live] = paletteRowsOfKind("live");
    expect(live?.textContent).toContain("frobnitz worker");
    // The matched substring is wrapped in <mark> (§2.3 highlighting).
    expect(within(live as HTMLElement).getByText("frobnitz").tagName).toBe("MARK");
  });

  test("lists sessions found by message text once each, with a snippet", async () => {
    const user = userEvent.setup({ advanceTimers: vi.advanceTimersByTime });
    const part = (text: string, match = false): SearchSnippetPart => ({ text, match });
    const position: ThreadItemPosition = { entry: 0, item: 1 };
    const hits: SearchHit[] = [{ transcriptKey: "k1", position, snippet: [part("ran "), part("search party", true)] }];
    const result = (ref: string, title: string, hits?: SearchHit[]): SearchResult => ({
      id: ref,
      ref,
      title,
      project: "proj",
      state: "ended",
      age: "1d",
      hits,
    });
    scriptSearch({
      live: [],
      past: [result("local:p1", "Planner one")],
      inSessions: [
        result("local:m2", "Quiet helper"),
        result("local:p1", "Planner one", hits),
        result("local:m1", "Old notes", hits),
      ],
    });

    render(
      <NeedsYouProvider>
        <CommandPalette />
      </NeedsYouProvider>,
    );
    act(() => openPalette());
    await user.type(screen.getByRole("combobox"), "frobnitz");

    await waitFor(() => expect(paletteSection("messages")).not.toBeNull());
    // The message rows come after the Past rows, and a session already listed
    // as a live or past row gets no second row.
    expect(paletteSection("past")?.compareDocumentPosition(paletteSection("messages") as Node)).toBe(
      Node.DOCUMENT_POSITION_FOLLOWING,
    );
    const rows = paletteRowsOfKind("message");
    expect(rows).toHaveLength(2);
    expect(rows[0]?.textContent).toContain("Quiet helper");
    expect(rows[1]?.textContent).toContain("Old notes");
    const plannerRows = screen.getAllByRole("option").filter((row) => row.textContent?.includes("Planner one"));
    expect(plannerRows).toHaveLength(1);
    expect(within(plannerRows[0] as HTMLElement).getByText("search party").tagName).toBe("MARK");
    expect(within(rows[1] as HTMLElement).getByText("search party").tagName).toBe("MARK");

    await user.click(rows[1] as HTMLElement);

    await waitFor(() => expect(window.location.pathname).toBe(`/s/${encodeURIComponent("local:m1")}`));
  });

  test("the focused session's own message match adds no row ahead of its In session rows", async () => {
    const user = userEvent.setup({ advanceTimers: vi.advanceTimersByTime });
    const hits: SearchHit[] = [
      { transcriptKey: "k1", position: { entry: 0, item: 1 }, snippet: [{ text: "search party", match: true }] },
    ];
    const found = (ref: string, title: string): SearchResult => ({
      id: ref,
      ref,
      title,
      project: "proj",
      state: "ended",
      age: "1d",
      hits,
    });
    scriptSearch({ live: [], past: [], inSessions: [found("ref_a", "Open session"), found("local:m1", "Old notes")] });
    focusSession("ref_a", { turns: [turn([item("msg1", "the search party met")])] });
    const request = renderHook(() => useFindRequest("ref_a", "p1"));

    render(
      <>
        <NeedsYouProvider>
          <CommandPalette />
        </NeedsYouProvider>
        <FindProbe />
      </>,
    );
    act(() => openPalette());
    await user.type(screen.getByRole("combobox"), "search party");

    // A row that opened the session already open would only take the default
    // selection away from the transcript row Find can land on.
    await waitFor(() => expect(paletteRowsOfKind("message")).toHaveLength(1));
    expect(paletteRowsOfKind("message")[0]?.textContent).toContain("Old notes");
    expect(paletteRowsOfKind("insession")[0]?.getAttribute("aria-selected")).toBe("true");

    await user.keyboard("{Enter}");

    await waitFor(() => expect(request.result.current).toMatchObject({ query: "search party", itemId: "msg1" }));
  });

  test("the open session keeps the hub's row when its own scan cannot find the words", async () => {
    const user = userEvent.setup({ advanceTimers: vi.advanceTimersByTime });
    const hits: SearchHit[] = [
      {
        transcriptKey: "k1",
        position: { entry: 0, item: 1 },
        snippet: [
          { text: "search, ", match: true },
          { text: "party", match: true },
        ],
      },
    ];
    scriptSearch({
      live: [],
      past: [],
      inSessions: [
        { id: "ref_a", ref: "ref_a", title: "Open session", project: "proj", state: "active", age: "now", hits },
      ],
    });
    // The hub matches a quoted phrase across the comma; the palette's own scan
    // looks for the words as typed, so it has no row for this reply.
    focusSession("ref_a", { turns: [turn([item("msg1", "the search, party met")])] });

    render(
      <NeedsYouProvider>
        <CommandPalette />
      </NeedsYouProvider>,
    );
    act(() => openPalette());
    await user.type(screen.getByRole("combobox"), '"search party"');

    expect(paletteRowsOfKind("insession")).toHaveLength(0);
    await waitFor(() => expect(paletteRowsOfKind("message")).toHaveLength(1));
    expect(within(paletteRowsOfKind("message")[0] as HTMLElement).getByText("party").tagName).toBe("MARK");
  });

  test("opens the first session found by message text on Enter", async () => {
    const user = userEvent.setup({ advanceTimers: vi.advanceTimersByTime });
    const hits: SearchHit[] = [
      { transcriptKey: "k1", position: { entry: 0, item: 1 }, snippet: [{ text: "ran search party", match: true }] },
    ];
    scriptSearch({
      live: [],
      past: [],
      inSessions: [
        { id: "local:m1", ref: "local:m1", title: "Old notes", project: "proj", state: "ended", age: "1d", hits },
      ],
    });

    render(
      <NeedsYouProvider>
        <CommandPalette />
      </NeedsYouProvider>,
    );
    act(() => openPalette());
    await user.type(screen.getByRole("combobox"), "search party");
    await waitFor(() => expect(paletteRowsOfKind("message")).toHaveLength(1));
    expect(paletteRowsOfKind("message")[0]?.getAttribute("aria-selected")).toBe("true");

    await user.keyboard("{Enter}");

    await waitFor(() => expect(window.location.pathname).toBe(`/s/${encodeURIComponent("local:m1")}`));
  });

  // --- grouped subagent hits ---

  // A matching subagent nests under its top-level session's row. The parent
  // here has no row of its own, so the palette synthesizes a greyed anchor
  // that still opens the parent session, and the Past count counts matches,
  // not anchors.
  test("a matching subagent nests under a greyed synthesized anchor", async () => {
    const user = userEvent.setup({ advanceTimers: vi.advanceTimersByTime });
    scriptSearch({
      live: [],
      past: [
        {
          id: "sub1",
          ref: "local:sub1",
          title: "delegate frobnitz",
          project: "proj",
          state: "ended",
          age: "2h",
          topLevel: { id: "root1", ref: "local:root1", title: "Alpha root", state: "ended", age: "3h" },
        },
      ],
    });

    render(
      <NeedsYouProvider>
        <CommandPalette />
      </NeedsYouProvider>,
    );
    act(() => openPalette());
    await user.type(screen.getByRole("combobox"), "frobnitz");

    await waitFor(() => expect(paletteSection("past")).not.toBeNull());
    // The header's words are copy; its trailing count is the behavior.
    expect(paletteSection("past")?.textContent).toMatch(/1$/);
    const indirect = paletteIndirectRows();
    const nested = paletteNestedRows();
    expect(indirect).toHaveLength(1);
    expect(nested).toHaveLength(1);
    // The anchor comes first, the subagent nests under it.
    expect(indirect[0]?.textContent).toContain("Alpha root");
    expect(indirect[0]?.compareDocumentPosition(nested[0] as Node)).toBe(Node.DOCUMENT_POSITION_FOLLOWING);
    expect(nested[0]?.textContent).toContain("delegate frobnitz");
  });

  test("Enter on a greyed anchor opens the parent session; ArrowDown then Enter opens the subagent", async () => {
    const user = userEvent.setup({ advanceTimers: vi.advanceTimersByTime });
    scriptSearch({
      live: [],
      past: [
        {
          id: "sub1",
          ref: "local:sub1",
          title: "delegate frobnitz",
          project: "proj",
          state: "ended",
          age: "2h",
          topLevel: { id: "root1", ref: "local:root1", title: "Alpha root", state: "ended", age: "3h" },
        },
      ],
    });

    render(
      <NeedsYouProvider>
        <CommandPalette />
      </NeedsYouProvider>,
    );
    act(() => openPalette());
    await user.type(screen.getByRole("combobox"), "frobnitz");
    await waitFor(() => expect(paletteIndirectRows()).toHaveLength(1));

    // The active row is the greyed anchor: it opens the parent, not the child.
    await user.keyboard("{Enter}");
    expect(decodeURIComponent(window.location.pathname)).toBe("/s/local:root1");

    // Walk down to the nested child: it opens the subagent's own session.
    window.history.replaceState(null, "", "/");
    act(() => openPalette());
    await user.type(screen.getByRole("combobox"), "frobnitz");
    await waitFor(() => expect(paletteNestedRows()).toHaveLength(1));
    await user.keyboard("{ArrowDown}");
    await user.keyboard("{Enter}");
    expect(decodeURIComponent(window.location.pathname)).toBe("/s/local:sub1");
  });

  // A live parent that matched keeps one row per session: its ended
  // subagent's hits nest under its Live row, and the Past section carries
  // nothing for the group.
  test("a matched live parent nests its subagent hits under its Live row", async () => {
    const user = userEvent.setup({ advanceTimers: vi.advanceTimersByTime });
    scriptSearch({
      live: [{ id: "root1", ref: "local:root1", title: "frobnitz root", project: "proj", state: "active", age: "now" }],
      past: [
        {
          id: "sub1",
          ref: "local:sub1",
          title: "delegate",
          project: "proj",
          state: "ended",
          age: "2h",
          topLevel: { id: "root1", ref: "local:root1", title: "frobnitz root", state: "active", age: "now" },
        },
      ],
    });

    render(
      <NeedsYouProvider>
        <CommandPalette />
      </NeedsYouProvider>,
    );
    act(() => openPalette());
    await user.type(screen.getByRole("combobox"), "frobnitz");

    await waitFor(() => expect(paletteSection("live")).not.toBeNull());
    expect(paletteSection("past")).toBeNull();
    const nested = paletteNestedRows();
    expect(nested).toHaveLength(1);
    expect(nested[0]?.textContent).toContain("delegate");
    // The nested child sits directly under its live anchor.
    const live = paletteRowsOfKind("live");
    expect(live).toHaveLength(1);
    expect(live[0]?.compareDocumentPosition(nested[0] as Node)).toBe(Node.DOCUMENT_POSITION_FOLLOWING);
    // The pulled-into-Live layout is keyboard-walked: ArrowDown lands on the
    // nested child, and Enter opens the subagent's own session.
    await user.keyboard("{ArrowDown}");
    await user.keyboard("{Enter}");
    expect(decodeURIComponent(window.location.pathname)).toBe("/s/local:sub1");
  });

  // An older hub answers without topLevel: rows render exactly as before,
  // flat, and the counts stay the response's own.
  test("a topLevel-less response renders flat rows as before", async () => {
    const user = userEvent.setup({ advanceTimers: vi.advanceTimersByTime });
    scriptSearch({
      live: [{ id: "l1", ref: "local:l1", title: "frobnitz live", project: "proj", state: "active", age: "now" }],
      past: [
        { id: "p1", ref: "local:p1", title: "frobnitz one", project: "old", state: "ended", age: "2h" },
        { id: "p2", ref: "local:p2", title: "frobnitz two", project: "old", state: "ended", age: "4h" },
      ],
    });

    render(
      <NeedsYouProvider>
        <CommandPalette />
      </NeedsYouProvider>,
    );
    act(() => openPalette());
    await user.type(screen.getByRole("combobox"), "frobnitz");

    await waitFor(() => expect(paletteSection("past")).not.toBeNull());
    expect(paletteSection("past")?.textContent).toMatch(/2$/);
    expect(paletteRowsOfKind("past")).toHaveLength(2);
    expect(paletteNestedRows()).toHaveLength(0);
    expect(paletteIndirectRows()).toHaveLength(0);
  });

  // Typed against the real SearchResult, not Record<string, unknown>: `ref` is
  // required now (see search.ts), and a fixture omitting it would be describing
  // a response the hub cannot produce.
  async function searchLiveRow(user: ReturnType<typeof userEvent.setup>, result: SearchResult, term: string) {
    scriptSearch({ live: [result], past: [] });
    render(
      <NeedsYouProvider>
        <CommandPalette />
      </NeedsYouProvider>,
    );
    act(() => openPalette());
    await user.type(screen.getByRole("combobox"), term);
    await waitFor(() => expect(paletteSection("live")).not.toBeNull());
    return screen.getAllByRole("option").find((o) => o.textContent?.includes(term)) as HTMLElement;
  }

  // One ref form, and the type is what enforces it: a hit with no ref is not a
  // state this code can be in, so there is no runtime fallback to test. The hub
  // sets Ref at both construction sites and its field carries no omitempty.
  test("a search result is opened by its qualified ref", async () => {
    const user = userEvent.setup({ advanceTimers: vi.advanceTimersByTime });
    const row = await searchLiveRow(
      user,
      { id: "bare123", ref: "local:qualified", title: "reffuls", project: "p", state: "active", age: "now" },
      "reffuls",
    );
    await user.click(row);
    expect(decodeURIComponent(window.location.pathname)).toBe("/s/local:qualified");
  });

  // An approval blocks its turn mid-tool, so the result's wire state stays
  // "active": the dot must read approval_pending, not the state alone, the
  // same rule #2560 gave the rail's needs-you dot (#2567).
  test("a live search result waiting on an approval shows a needs-you dot, not a working one", async () => {
    const user = userEvent.setup({ advanceTimers: vi.advanceTimersByTime });
    const live = await searchLiveRow(
      user,
      {
        id: "local:a",
        ref: "local:local:a",
        title: "frobnitz worker",
        project: "proj",
        state: "active",
        age: "now",
        approvalPending: true,
      },
      "frobnitz",
    );
    expect(within(live).getByRole("img", { name: "Needs you" })).toBeTruthy();
  });

  test("a failed search raises an alert in the results in place of any rows", async () => {
    const user = userEvent.setup({ advanceTimers: vi.advanceTimersByTime });
    scriptSearchFailure();

    render(
      <NeedsYouProvider>
        <CommandPalette />
      </NeedsYouProvider>,
    );
    act(() => openPalette());
    await user.type(screen.getByRole("combobox"), "query");

    const results = screen.getByRole("listbox");
    await waitFor(() => expect(within(results).getByRole("alert")).toBeTruthy());
    expect(within(results).queryAllByRole("option")).toHaveLength(0);
  });

  test("a failed search still raises an alert when commands match the query", async () => {
    const user = userEvent.setup({ advanceTimers: vi.advanceTimersByTime });
    scriptSearchFailure();

    render(
      <NeedsYouProvider>
        <CommandPalette />
      </NeedsYouProvider>,
    );
    act(() => openPalette());
    await user.type(screen.getByRole("combobox"), "settings");

    const results = screen.getByRole("listbox");
    await waitFor(() => expect(within(results).getByRole("alert")).toBeTruthy());
    expect(within(results).getAllByRole("option").length).toBeGreaterThan(0);
  });

  test("Mod+Enter on a search result opens it in a new tab", async () => {
    const user = userEvent.setup({ advanceTimers: vi.advanceTimersByTime });
    const anchors = captureNewTabs();
    scriptSearch({
      live: [{ id: "live1", ref: "local:live1", title: "live result", project: "p", state: "active", age: "now" }],
      past: [],
    });

    render(
      <NeedsYouProvider>
        <CommandPalette />
      </NeedsYouProvider>,
    );
    act(() => openPalette());
    await user.type(screen.getByRole("combobox"), "live");

    await waitFor(() => expect(paletteSection("live")).not.toBeNull());
    await user.keyboard("{Meta>}{Enter}{/Meta}");

    // The anchor's rel keeps the opened tab from copying this tab's
    // sessionStorage - the per-client mutation identity lives there, and a
    // shared identity would let both tabs claim each other's durable sends.
    expect(openedNewTab(anchors)).toEqual({
      url: "/s/local%3Alive1",
      target: "_blank",
      rel: NEW_TAB_POLICY,
    });
  });

  test("clicking a past search result navigates to the session", async () => {
    const user = userEvent.setup({ advanceTimers: vi.advanceTimersByTime });
    scriptSearch({
      live: [],
      past: [{ id: "past1", ref: "local:past1", title: "old session", project: "p", state: "ended", age: "2h" }],
    });

    render(
      <NeedsYouProvider>
        <CommandPalette />
      </NeedsYouProvider>,
    );
    act(() => openPalette());
    await user.type(screen.getByRole("combobox"), "old");

    await waitFor(() => expect(paletteSection("past")).not.toBeNull());
    const [row] = paletteRowsOfKind("past");
    await user.click(row as HTMLElement);

    expect(decodeURIComponent(window.location.pathname)).toBe("/s/local:past1");
  });
});

// --- keyboard navigation ---

test("the arrow keys move the active row (aria-selected) and wrap at both ends", async () => {
  const user = userEvent.setup();
  render(
    <NeedsYouProvider>
      <CommandPalette />
    </NeedsYouProvider>,
  );
  act(() => openPalette("/"));
  const options = screen.getAllByRole("option");
  expect(options[0]?.getAttribute("aria-selected")).toBe("true");
  await user.keyboard("{ArrowDown}");
  expect(screen.getAllByRole("option")[1]?.getAttribute("aria-selected")).toBe("true");
  expect(screen.getAllByRole("option")[0]?.getAttribute("aria-selected")).toBe("false");
  await user.keyboard("{ArrowUp}{ArrowUp}");
  expect(screen.getAllByRole("option").at(-1)?.getAttribute("aria-selected")).toBe("true");
  await user.keyboard("{ArrowDown}");
  expect(screen.getAllByRole("option")[0]?.getAttribute("aria-selected")).toBe("true");
});

test("Enter on an exact app-global command name runs it", async () => {
  const user = userEvent.setup();
  render(
    <NeedsYouProvider>
      <CommandPalette />
    </NeedsYouProvider>,
  );
  act(() => openPalette("/settings"));

  await user.keyboard("{Enter}");

  expect(window.location.pathname).toBe("/settings");
  expect(screen.queryByRole("dialog")).toBeNull();
});

test("Enter on an exact session-scoped command name (/status) hands off to the composer instead of running it", async () => {
  const user = userEvent.setup();
  const send = vi.spyOn(threadsStore.getState(), "send").mockResolvedValue();
  focusSession("ref_a", { diagnostics: { plugins: [{ name: "p" }] } });
  render(
    <NeedsYouProvider>
      <CommandPalette />
    </NeedsYouProvider>,
  );
  act(() => openPalette("/status"));

  await user.keyboard("{Enter}");

  // /status used to toggle the sessionDetails workspace pane directly - the
  // palette no longer runs ANY session command itself (2026-08-14 decision).
  expect(isPaneOpen(workspaceStore.getState(), "sessionDetails", { ref: "ref_a" })).toBe(false);
  expect(send).not.toHaveBeenCalled();
  const { result: insert } = renderHook(() => useQuoteInsertRequest("ref_a"));
  expect(insert.current?.text).toBe("/status ");
  expect(screen.queryByRole("dialog")).toBeNull();
});

test("Enter on a fuzzy near-miss of a session-scoped command name (/stat) still hands off, not a raw send", async () => {
  const user = userEvent.setup();
  const send = vi.spyOn(threadsStore.getState(), "send").mockResolvedValue();
  focusSession("ref_a", { diagnostics: { plugins: [{ name: "p" }, { name: "q" }] } });
  render(
    <NeedsYouProvider>
      <CommandPalette />
    </NeedsYouProvider>,
  );
  act(() => openPalette("/stat"));

  await user.keyboard("{Enter}");

  expect(send).not.toHaveBeenCalled();
  const { result: insert } = renderHook(() => useQuoteInsertRequest("ref_a"));
  expect(insert.current?.text).toBe("/stat ");
  expect(screen.queryByRole("dialog")).toBeNull();
});

test("Enter on an unknown slash command sends the raw query - the escape hatch for genuinely unrecognized text", async () => {
  const user = userEvent.setup();
  const send = vi.spyOn(threadsStore.getState(), "send").mockResolvedValue();
  focusSession("ref_a");
  render(
    <NeedsYouProvider>
      <CommandPalette />
    </NeedsYouProvider>,
  );
  act(() => openPalette("/frobnicate main"));

  await user.keyboard("{Enter}");

  expect(send).toHaveBeenCalledWith("ref_a", "/frobnicate main");
  expect(screen.queryByRole("dialog")).toBeNull();
});

// RoboRev Low (PR 1393 fresh review, 0708b9b): the slash fallthrough fired the
// raw text at the focused session with `void` - on a recovery-fenced local
// session the store's shared admission refuses the send, and the unhandled
// rejection closed the palette and silently lost the typed input. The
// fallthrough must keep the composer's failure contract for a refused send:
// surface why the text went nowhere (the fenced admission's own refusal among
// the reasons) and keep the palette open so the input survives.
test("Enter on an unknown slash command against a fenced session toasts the refusal and keeps the palette open", async () => {
  const user = userEvent.setup();
  focusSession("local:ref_a");
  // A Stop this page started is its own fence while it drains: the hub holds
  // Stopping > 0 and refuses turn/start even though the snapshot reads idle.
  // This is deliberately NOT the Send-resumes face (which excludes a draining
  // Stop), so the fallthrough's refusal path is what runs here.
  act(() => {
    threadsStore.setState((state) => ({ stoppingRefs: new Set(state.stoppingRefs).add("local:ref_a") }));
  });
  render(
    <NeedsYouProvider>
      <CommandPalette />
    </NeedsYouProvider>,
  );
  const send = vi.spyOn(threadsStore.getState(), "send");
  act(() => openPalette("/frobnicate main"));

  await user.keyboard("{Enter}");

  // The admission's own refusal surfaces as an error toast, the palette stays
  // open with the typed text, and the rejection never escapes unhandled.
  const refusal: Error = await send.mock.results[0]?.value.catch((err: Error) => err);
  expect(refusal).toBeInstanceOf(Error);
  await waitFor(() => expect(getToasts()).toEqual([expect.objectContaining({ kind: "error", text: refusal.message })]));
  expect(screen.getByRole("dialog")).toBeTruthy();
  expect((screen.getByRole("combobox") as HTMLInputElement).value).toBe("/frobnicate main");
});

// R09: the palette's slash fallthrough is one of the direct callers of the
// shared store send, so a Send-resumes fenced ref inherits the whole journey
// here. The raw text parks durably, the store drives the resume, and the parked
// turn/start drains once after the resume's hydration reconciles the uncertain
// row. The palette closes on the durable accept, before the resume lands.
test("Enter on an unknown slash command against a Send-resumes fenced session parks the send, drives the resume, closes the palette, and drains once", async () => {
  vi.stubGlobal("indexedDB", new IDBFactory());
  const storage = new MutationOutboxIndexedDB();
  setMutationStorageForTests(storage);
  const user = userEvent.setup();
  const ref = "local:ref_a";
  const fake = new FakeClient("ready");
  connectionStore.getState().connect(fake);
  let resumed = false;
  let uncertain = "";
  const fenced = () =>
    wireThread(ref, {
      status: { type: "notLoaded" },
      evener: {
        ref,
        capabilities: { ...CAPS, send: false, queue: false },
        mutationStateAuthoritative: false,
        resumeRequired: true,
        queue: { revision: 0 },
      },
    });
  // The resumed, authoritative snapshot names the uncertain row as accepted,
  // which reconciles it.
  const idle = () =>
    wireThread(ref, {
      status: { type: "idle" },
      evener: {
        ref,
        capabilities: CAPS,
        mutationStateAuthoritative: true,
        queue: { revision: 1, clientMutationIds: [uncertain] },
      },
    });
  fake.on(
    "thread/read",
    ({ requestGeneration }) =>
      ({
        thread: resumed ? idle() : fenced(),
        bootGeneration: "1",
        epoch: 1,
        snapshot: { incarnation: "inc-1", length: 0 },
        requestGeneration,
      }) satisfies ThreadReadResponse,
  );
  let resumeRequested!: () => void;
  const requested = new Promise<void>((resolve) => {
    resumeRequested = resolve;
  });
  let resolveResume!: (response: ThreadReadResponse) => void;
  const heldResume = new Promise<ThreadReadResponse>((resolve) => {
    resolveResume = resolve;
  });
  fake.on("thread/resume", () => {
    resumeRequested();
    return heldResume;
  });
  let starts = 0;
  fake.on("turn/start", (params) => {
    starts += 1;
    return {
      receipt: {
        clientMutationId: params.clientMutationId,
        disposition: "applied",
        threadId: `thr_${ref}`,
        projectionState: "reflected",
      },
      turn: { id: "turn_1", status: "inProgress", itemsView: "" },
    };
  });
  // Track and hydrate the fenced ref: the fallthrough reads the focused pane's
  // session, and the driver's refreshThread needs a tracked ref to re-read.
  workspaceStore.setState({
    panes: [{ id: "p1", type: "session", params: { ref }, slot: "main" }],
    focusedPaneId: "p1",
  });
  await threadsStore.getState().ensureThread(ref);
  expect(threadsStore.getState().restartBlockingObligations.has(ref)).toBe(true);
  await act(async () => {
    const row = await storage.enqueueIntent({
      targetRef: ref,
      threadId: `thr_${ref}`,
      method: "turn/queue",
      payload: { ref, input: [{ type: "text", text: "uncertain" }] },
      attachments: [],
      optimisticDisplay: { method: "turn/queue", input: [{ type: "text", text: "uncertain" }] },
    });
    uncertain = row.clientMutationId;
    await storage.markUnknown(uncertain, "blockedUnknown");
    await refreshPendingTurnsProjection(ref);
  });
  await flushPendingTurnsProjectionForTests();
  render(
    <NeedsYouProvider>
      <CommandPalette />
      <Toast />
    </NeedsYouProvider>,
  );
  act(() => openPalette("/frobnicate main"));
  await user.keyboard("{Enter}");
  // The durable accept closes the palette before the resume lands.
  await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
  await act(async () => {
    await requested;
  });
  expect(fake.calls.filter((call) => call.method === "thread/resume")).toHaveLength(1);
  // The row is parked: nothing reached the wire while the resume was held.
  expect(starts).toBe(0);
  await act(async () => {
    resumed = true;
    resolveResume({ thread: idle() });
  });
  await flushPendingTurnsProjectionForTests();
  expect(threadsStore.getState().resumeFailures.size).toBe(0);
  // The resume RPC starts an entry read, whose authoritative reconciliation
  // clears the fence asynchronously, after pending-turn projection can settle.
  await waitFor(() => expect(threadsStore.getState().restartBlockingObligations.has(ref)).toBe(false));
  await waitFor(() => expect(starts).toBe(1));
  expect(starts).toBe(1);
});

// The failure arm: the palette still closes on the durable accept (the row is
// parked and Send remains the single action), and the resume's rejection
// surfaces through the composer's toast, which names the reason.
test("a Send-resumes fallthrough whose resume fails parks the row, closes the palette, and toasts through the composer", async () => {
  vi.stubGlobal("indexedDB", new IDBFactory());
  const storage = new MutationOutboxIndexedDB();
  setMutationStorageForTests(storage);
  const user = userEvent.setup();
  const ref = "local:ref_fail";
  const fake = new FakeClient("ready");
  connectionStore.getState().connect(fake);
  fake.on(
    "thread/read",
    () =>
      ({
        thread: wireThread(ref, {
          status: { type: "notLoaded" },
          evener: {
            ref,
            capabilities: { ...CAPS, send: false, queue: false },
            mutationStateAuthoritative: false,
            resumeRequired: true,
            queue: { revision: 0 },
          },
        }),
      }) satisfies ThreadReadResponse,
  );
  fake.on("thread/resume", () => {
    throw new Error("resume rejected");
  });
  let starts = 0;
  fake.on("turn/start", (params) => {
    starts += 1;
    return {
      receipt: {
        clientMutationId: params.clientMutationId,
        disposition: "applied",
        threadId: `thr_${ref}`,
        projectionState: "reflected",
      },
      turn: { id: "turn_1", status: "inProgress", itemsView: "" },
    };
  });
  workspaceStore.setState({
    panes: [{ id: "p1", type: "session", params: { ref }, slot: "main" }],
    focusedPaneId: "p1",
  });
  await threadsStore.getState().ensureThread(ref);
  render(
    <NeedsYouProvider>
      <CommandPalette />
      <Composer ref={ref} source={createTestComposerSource(ref)} focused={false} />
    </NeedsYouProvider>,
  );
  act(() => openPalette("/frobnicate main"));
  await user.keyboard("{Enter}");
  await waitFor(() =>
    expect(getToasts()).toContainEqual(
      expect.objectContaining({ kind: "error", text: expect.stringContaining("resume rejected") }),
    ),
  );
  expect(screen.queryByRole("dialog")).toBeNull();
  await flushPendingTurnsProjectionForTests();
  const rows = await storage.listOutbox(ref);
  expect(rows.map((record) => record.method)).toEqual(["turn/start"]);
  expect(starts).toBe(0);
});

// 2026-08-14: a picked session-scoped command - built-in OR plugin catalog -
// no longer runs from the palette at all (nor, for a plugin command, sends
// its qualified form immediately). Both now resolve to the SAME single
// handoff row, which inserts the RAW TEXT THE USER TYPED (not a resolved
// invocation - sessionScopedHandoffMatch only ever answers "does something
// match", never "which") via the SAME per-ref insert/focus seams
// SelectionQuote's "Quote in reply" already uses (quoteInsert.ts/
// composerFocus.ts). The composer's OWN inline slash menu is what resolves a
// plugin command's qualified "/plugin:name" form, once the user keeps typing
// there (slashCompletion.ts's mergeSlashCommands).

test("selecting a plugin catalog entry's handoff row inserts the raw typed text into the composer instead of sending", async () => {
  const user = userEvent.setup();
  const send = vi.spyOn(threadsStore.getState(), "send").mockResolvedValue();
  useCommandCatalog.setState({
    commands: [{ name: "review", pluginName: "p", source: "plugin" }],
  });
  focusSession("ref_a", { diagnostics: { plugins: [{ name: "p" }] } });
  render(
    <NeedsYouProvider>
      <CommandPalette />
    </NeedsYouProvider>,
  );
  act(() => openPalette("/review"));

  await user.click(screen.getByRole("option", { name: /Continue in the composer/ }));

  expect(send).not.toHaveBeenCalled();
  const { result: insert } = renderHook(() => useQuoteInsertRequest("ref_a"));
  expect(insert.current?.text).toBe("/review ");
  // SHOULD-FIX: "prefix", not the default "append" - a slash command only
  // parses at the draft's start, so it must land there even ahead of
  // whatever the user already typed, not after it.
  expect(insert.current?.placement).toBe("prefix");
  const { result: focus } = renderHook(() => useComposerFocusRequest("ref_a"));
  expect(focus.current).not.toBeUndefined();
  expect(screen.queryByRole("dialog")).toBeNull();
});

test("Enter on a plugin command with arguments hands off the FULL typed text, args included", async () => {
  const user = userEvent.setup();
  const send = vi.spyOn(threadsStore.getState(), "send").mockResolvedValue();
  useCommandCatalog.setState({
    commands: [{ name: "review", pluginName: "p", source: "plugin" }],
  });
  focusSession("ref_a", { diagnostics: { plugins: [{ name: "p" }] } });
  render(
    <NeedsYouProvider>
      <CommandPalette />
    </NeedsYouProvider>,
  );
  act(() => openPalette("/review main"));

  await user.keyboard("{Enter}");

  expect(send).not.toHaveBeenCalled();
  const { result: insert } = renderHook(() => useQuoteInsertRequest("ref_a"));
  expect(insert.current?.text).toBe("/review main ");
  expect(screen.queryByRole("dialog")).toBeNull();
});

test("a managed child's command handoff is unavailable until its composer returns", async () => {
  const user = userEvent.setup();
  const send = vi.spyOn(threadsStore.getState(), "send").mockResolvedValue();
  useCommandCatalog.setState({
    commands: [{ name: "review", pluginName: "p", source: "plugin" }],
  });
  focusSession("ref_a", {
    kind: "subagent",
    parentRef: "local:parent",
    instanceId: "parent-instance",
    diagnostics: { plugins: [{ name: "p" }] },
  });
  render(
    <NeedsYouProvider>
      <CommandPalette />
    </NeedsYouProvider>,
  );
  act(() => openPalette("/review"));
  const rows = paletteRowsOfKind("handoff");
  expect(rows).toHaveLength(1);
  expect(rows[0]!.getAttribute("aria-disabled")).toBe("true");
  await user.keyboard("{Enter}");
  expect(send).not.toHaveBeenCalled();
  const { result: insert } = renderHook(() => useQuoteInsertRequest("ref_a"));
  expect(insert.current).toBeUndefined();
  const { result: focus } = renderHook(() => useComposerFocusRequest("ref_a"));
  expect(focus.current).toBeUndefined();
});

test("two catalog entries sharing a name still collapse to ONE handoff row, not one per entry", async () => {
  useCommandCatalog.setState({
    commands: [
      { name: "review", pluginName: "p", source: "plugin" },
      { name: "review", pluginName: "q", source: "plugin" },
    ],
  });
  focusSession("ref_a", { diagnostics: { plugins: [{ name: "p" }, { name: "q" }] } });
  render(
    <NeedsYouProvider>
      <CommandPalette />
    </NeedsYouProvider>,
  );
  act(() => openPalette("/review"));

  expect(screen.getAllByRole("option", { name: /Continue in the composer/ })).toHaveLength(1);
});

test("openSearchPalette keeps unmatched slash paths (/home, /bin, /tmp/build.log) in literal search without sending, while keeping registered slash commands and desktop Cmd-K fallthrough", async () => {
  const user = userEvent.setup();
  const fake = new FakeClient();
  fake.on("evener/search", () => ({ live: [], past: [] }));
  fake.on("turn/start", (params) => ({
    receipt: {
      clientMutationId: params.clientMutationId,
      disposition: "applied",
      threadId: "thr_ref_a",
      projectionState: "reflected",
    },
    turn: { id: "t-slash", status: "inProgress", itemsView: "" },
  }));
  connectionStore.getState().connect(fake);
  focusSession("ref_a", {
    turns: [
      turn([
        item("i-home", "Check /home for user configs"),
        item("i-bin", "Inspect /bin helpers"),
        item("i-log", "Read /tmp/build.log output"),
        item("i-comment", "// inline comment marker"),
      ]),
    ],
  });
  const request = renderHook(() => useFindRequest("ref_a", "p1"));

  render(
    <NeedsYouProvider>
      <CommandPalette />
    </NeedsYouProvider>,
  );

  // 1. /home matches dashboard's "home" keyword, and "//" strips to empty under
  //    multi-slash stripping, but mobile Search only enters command mode for
  //    registered slash command name prefixes and skips command rows in literal
  //    slash search.
  for (const [literal, itemId] of [
    ["/home", "i-home"],
    ["/bin", "i-bin"],
    ["/tmp/build.log", "i-log"],
    ["//", "i-comment"],
  ] as const) {
    act(() => openSearchPalette());
    await user.type(screen.getByRole("combobox"), literal);
    expect(paletteRowsOfKind("command")).toHaveLength(0);
    expect(paletteRowsOfKind("insession")).toHaveLength(1);
    await user.keyboard("{Enter}");
    expect(screen.queryByRole("dialog")).toBeNull();
    expect(fake.calls.some((call) => call.method === "turn/start")).toBe(false);
    expect(request.result.current).toMatchObject({ query: literal, target: "p1", itemId });
  }

  // 1b. Submitting "//" with a competing Live session match still selects the
  //     in-session hit instead of stripping both slashes to empty and picking row 0.
  fake.on("evener/search", () => ({
    live: [{ id: "ref_a", ref: "ref_a", title: "Review // comments", project: "proj", state: "active", age: "now" }],
    past: [],
  }));
  act(() => openSearchPalette());
  await user.type(screen.getByRole("combobox"), "//");
  await waitFor(() => expect(paletteRowsOfKind("live")).toHaveLength(1));
  expect(paletteRowsOfKind("command")).toHaveLength(0);
  expect(paletteRowsOfKind("insession")[0]?.getAttribute("aria-selected")).toBe("true");
  expect(paletteRowsOfKind("live")[0]?.getAttribute("aria-selected")).toBe("false");
  await user.keyboard("{Enter}");
  expect(request.result.current).toMatchObject({ query: "//", target: "p1", itemId: "i-comment" });

  // 1c. Submitting literal slash queries with no matches ("//" or "/open", whose
  //     word matches "Open settings" by title) skips command matching and leaves
  //     the palette open instead of firing a command.
  fake.on("evener/search", () => ({ live: [], past: [] }));
  window.history.replaceState({}, "", "/s/ref_a");
  focusSession("ref_a", { turns: [turn([item("i-plain", "no slash matches here")])] });
  for (const literal of ["//", "/open"] as const) {
    act(() => openSearchPalette());
    await user.type(screen.getByRole("combobox"), literal);
    expect(paletteRowsOfKind("command")).toHaveLength(0);
    expect(paletteRowsOfKind("insession")).toHaveLength(0);
    await user.keyboard("{Enter}");
    expect(screen.getByRole("dialog")).toBeTruthy();
    expect(window.location.pathname).toBe("/s/ref_a");
  }

  // 2. Bare "/" and registered slash command prefixes remain in command-filter mode.
  act(() => openSearchPalette());
  await user.type(screen.getByRole("combobox"), "/set");
  expect(paletteRowsOfKind("command").length).toBeGreaterThan(0);

  // 3. Desktop Cmd-K preserves raw slash-message fallthrough for /tmp/build.log.
  act(() => openPalette());
  await user.type(screen.getByRole("combobox"), "/tmp/build.log");
  await user.keyboard("{Enter}");
  await waitFor(() => expect(fake.calls.some((call) => call.method === "turn/start")).toBe(true));
});

test("openSearchPalette prioritizes transcript matches ahead of Live rows and exact commands on Enter while preserving explicit selection and Cmd-K defaults", async () => {
  const user = userEvent.setup();
  scriptSearch({
    live: [{ id: "ref_a", ref: "ref_a", title: "Settings review", project: "proj", state: "active", age: "now" }],
    past: [],
  });
  focusSession("ref_a", {
    turns: [turn([item("i-settings", "Adjust the settings file before deploying")])],
  });
  const request = renderHook(() => useFindRequest("ref_a", "p1"));
  window.history.replaceState({}, "", "/s/ref_a");

  render(
    <NeedsYouProvider>
      <CommandPalette />
    </NeedsYouProvider>,
  );

  // 1. Mobile Search magnifier prioritizes the transcript hit over both Open settings and Live "Settings review".
  act(() => openSearchPalette());
  await user.type(screen.getByRole("combobox"), "settings");
  await waitFor(() => expect(paletteRowsOfKind("live")).toHaveLength(1));
  expect(paletteRowsOfKind("insession")[0]?.getAttribute("aria-selected")).toBe("true");
  expect(paletteRowsOfKind("live")[0]?.getAttribute("aria-selected")).toBe("false");
  expect(paletteRowsOfKind("command")[0]?.getAttribute("aria-selected")).toBe("false");
  await user.keyboard("{Enter}");
  expect(screen.queryByRole("dialog")).toBeNull();
  expect(window.location.pathname).toBe("/s/ref_a");
  expect(request.result.current).toMatchObject({ query: "settings", target: "p1", itemId: "i-settings" });

  // 2. Explicit ArrowUp past Live to Open settings still navigates to /settings.
  act(() => openSearchPalette());
  await user.type(screen.getByRole("combobox"), "settings");
  await waitFor(() => expect(paletteRowsOfKind("live")).toHaveLength(1));
  await user.keyboard("{ArrowUp}");
  expect(paletteRowsOfKind("live")[0]?.getAttribute("aria-selected")).toBe("true");
  await user.keyboard("{ArrowUp}");
  expect(paletteRowsOfKind("command")[0]?.getAttribute("aria-selected")).toBe("true");
  await user.keyboard("{Enter}");
  await waitFor(() => expect(window.location.pathname).toBe("/settings"));

  // 3. Explicit slash command from magnifier keeps command priority.
  window.history.replaceState({}, "", "/s/ref_a");
  act(() => openSearchPalette());
  await user.type(screen.getByRole("combobox"), "/settings");
  expect(paletteRowsOfKind("command")[0]?.getAttribute("aria-selected")).toBe("true");
  await user.keyboard("{Enter}");
  await waitFor(() => expect(window.location.pathname).toBe("/settings"));

  // 4. Desktop Cmd-K preserves exact-command priority for plain-text "settings".
  window.history.replaceState({}, "", "/s/ref_a");
  act(() => openPalette());
  await user.type(screen.getByRole("combobox"), "settings");
  await waitFor(() => expect(paletteRowsOfKind("live")).toHaveLength(1));
  expect(paletteRowsOfKind("command")[0]?.getAttribute("aria-selected")).toBe("true");
  await user.keyboard("{Enter}");
  await waitFor(() => expect(window.location.pathname).toBe("/settings"));
});

test("ignores IME composition Enter and Escape (isComposing and keyCode 229) without submitting or closing the palette", async () => {
  const user = userEvent.setup();
  scriptSearch({ live: [], past: [] });
  focusSession("ref_a", {
    turns: [turn([item("i-jp", "設定ファイルを確認")])],
  });
  const request = renderHook(() => useFindRequest("ref_a", "p1"));

  render(
    <NeedsYouProvider>
      <CommandPalette />
    </NeedsYouProvider>,
  );

  act(() => openSearchPalette());
  const input = screen.getByRole("combobox") as HTMLInputElement;
  await user.type(input, "設定");
  expect(paletteRowsOfKind("insession")).toHaveLength(1);
  expect(paletteRowsOfKind("insession")[0]?.getAttribute("aria-selected")).toBe("true");

  // 1. IME composition Enter with isComposing: true must leave palette open without handing off.
  fireEvent.keyDown(input, { key: "Enter", isComposing: true });
  expect(screen.getByRole("dialog")).toBeTruthy();
  expect(request.result.current).toBeUndefined();

  // 2. Legacy IME commit keydown reporting keyCode 229 without isComposing must also be ignored.
  fireEvent.keyDown(input, { key: "Enter", keyCode: 229 });
  expect(screen.getByRole("dialog")).toBeTruthy();
  expect(request.result.current).toBeUndefined();

  // 3. IME composition Escape (isComposing or keyCode 229) must not bubble to OverlayPanel
  //    to close the palette, and must leave defaultPrevented false for the browser IME.
  const composingEsc = new KeyboardEvent("keydown", { key: "Escape", bubbles: true, cancelable: true });
  Object.defineProperty(composingEsc, "isComposing", { value: true });
  expect(fireEvent(input, composingEsc)).toBe(true);
  expect(composingEsc.defaultPrevented).toBe(false);
  expect(screen.getByRole("dialog")).toBeTruthy();
  expect(input.value).toBe("設定");

  const legacyEsc = new KeyboardEvent("keydown", { key: "Escape", bubbles: true, cancelable: true });
  Object.defineProperty(legacyEsc, "keyCode", { value: 229 });
  expect(fireEvent(input, legacyEsc)).toBe(true);
  expect(legacyEsc.defaultPrevented).toBe(false);
  expect(screen.getByRole("dialog")).toBeTruthy();
  expect(input.value).toBe("設定");

  // 4. Subsequent plain Enter activates the highlighted transcript match.
  await user.keyboard("{Enter}");
  expect(screen.queryByRole("dialog")).toBeNull();
  expect(request.result.current).toMatchObject({ query: "設定", target: "p1", itemId: "i-jp" });

  // 5. Plain Escape after composition ends still closes the palette normally.
  act(() => openSearchPalette());
  await user.type(screen.getByRole("combobox"), "設定");
  await user.keyboard("{Escape}");
  expect(screen.queryByRole("dialog")).toBeNull();
});

test("openSearchPalette offers Search older messages when a paged session has older history and no loaded transcript match", async () => {
  const user = userEvent.setup();
  const fake = new FakeClient("ready");
  fake.on("evener/search", () => ({ live: [], past: [] }));
  fake.on("thread/read", ({ requestGeneration }) => ({
    thread: {
      ...wireThread("ref_a", {
        status: { type: "idle" },
        evener: { ref: "ref_a", instanceId: "thread-a", capabilities: CAPS, queue: { revision: 0 } },
      }),
      turns: [
        {
          id: "t1",
          status: "completed" as const,
          itemsView: "full" as const,
          items: [
            {
              id: "i-recent",
              turnId: "t1",
              type: "agentMessage" as const,
              text: "recent turn without the older needle",
            },
          ],
        },
      ],
    },
    bootGeneration: "1",
    epoch: 1,
    snapshot: { incarnation: "inc-a", length: 1 },
    requestGeneration,
    olderCursor: "page-0",
  }));
  fake.on("thread/turns/list", () => ({
    data: [
      {
        id: "t-older",
        status: "completed" as const,
        itemsView: "full" as const,
        items: [
          { id: "i-older", turnId: "t-older", type: "agentMessage" as const, text: "archived-needle in older turn" },
        ],
      },
    ],
    nextCursor: undefined,
  }));
  connectionStore.getState().connect(fake);
  workspaceStore.setState({
    panes: [{ id: "p1", type: "session", params: { ref: "ref_a" }, slot: "main" }],
    focusedPaneId: "p1",
  });
  await threadsStore.getState().ensureThread("ref_a");
  try {
    const request = renderHook(() => useFindRequest("ref_a", "p1"));

    render(
      <NeedsYouProvider>
        <CommandPalette />
      </NeedsYouProvider>,
    );

    // 1. Mobile Search in a paged session selects Search older messages once hub search settles with no matching session or exact command,
    //    pages older history inline on Enter, and then hands off to Find on the newly loaded hit.
    act(() => openSearchPalette());
    await user.type(screen.getByRole("combobox"), "archived-needle");
    expect(paletteRowsOfKind("insession")).toHaveLength(0);
    expect(paletteRowsOfKind("searchOlder")).toHaveLength(1);
    await waitFor(() => expect(paletteRowsOfKind("searchOlder")[0]?.getAttribute("aria-selected")).toBe("true"));

    await user.keyboard("{Enter}");
    await waitFor(() => expect(paletteRowsOfKind("insession")).toHaveLength(1));
    expect(screen.getByRole("dialog")).toBeTruthy();
    expect(paletteRowsOfKind("searchOlder")).toHaveLength(0);
    expect(paletteRowsOfKind("insession")[0]?.getAttribute("aria-selected")).toBe("true");
    await user.keyboard("{Enter}");
    expect(screen.queryByRole("dialog")).toBeNull();
    expect(request.result.current).toMatchObject({ query: "archived-needle", target: "p1", itemId: "i-older" });

    // 2. When another Live session matches, default selection picks the matching session on Enter
    //    while keeping Search older messages and the Find in session header action available to tap.
    fake.on("evener/search", () => ({
      live: [{ id: "ref_b", ref: "ref_b", title: "Release checklist", project: "proj", state: "active", age: "now" }],
      past: [],
    }));
    focusSession("ref_a", {
      olderCursor: "page-0",
      turns: [turn([item("i-recent", "recent turn without the older needle")])],
    });
    window.history.replaceState({}, "", "/s/ref_a");
    act(() => openSearchPalette());
    await user.type(screen.getByRole("combobox"), "Release checklist");
    await waitFor(() => expect(paletteRowsOfKind("live")).toHaveLength(1));
    expect(paletteRowsOfKind("searchOlder")).toHaveLength(1);
    expect(paletteRowsOfKind("live")[0]?.getAttribute("aria-selected")).toBe("true");
    expect(paletteRowsOfKind("searchOlder")[0]?.getAttribute("aria-selected")).toBe("false");
    await user.keyboard("{Enter}");
    expect(screen.queryByRole("dialog")).toBeNull();
    expect(window.location.pathname).toBe("/s/ref_b");

    // Re-open in ref_a and tap the Find in session section action even while the Live session matches.
    focusSession("ref_a", {
      olderCursor: "page-0",
      turns: [turn([item("i-recent", "recent turn without the older needle")])],
    });
    act(() => openSearchPalette());
    await user.type(screen.getByRole("combobox"), "Release checklist");
    await waitFor(() => expect(paletteRowsOfKind("live")).toHaveLength(1));
    await user.click(screen.getByTestId("palette-open-find"));
    expect(screen.queryByRole("dialog")).toBeNull();
    expect(request.result.current).toMatchObject({ query: "Release checklist", target: "p1" });
    expect(request.result.current?.itemId).toBeUndefined();

    // 3. When an exact command matches and hub search settles with no loaded turn or session match, default selection picks
    //    the exact command while keeping Search older messages available to tap.
    fake.on("evener/search", () => ({ live: [], past: [] }));
    window.history.replaceState({}, "", "/s/ref_a");
    act(() => openSearchPalette());
    await user.type(screen.getByRole("combobox"), "settings");
    expect(paletteRowsOfKind("command").length).toBeGreaterThan(0);
    expect(paletteRowsOfKind("searchOlder")).toHaveLength(1);
    await waitFor(() => expect(paletteRowsOfKind("command")[0]?.getAttribute("aria-selected")).toBe("true"));
    expect(paletteRowsOfKind("searchOlder")[0]?.getAttribute("aria-selected")).toBe("false");
    await user.keyboard("{Enter}");
    await waitFor(() => expect(window.location.pathname).toBe("/settings"));

    // 4. When a loaded turn matches, default selection lands on the loaded hit while Search older messages remains available.
    window.history.replaceState({}, "", "/s/ref_a");
    act(() => openSearchPalette());
    await user.type(screen.getByRole("combobox"), "recent");
    expect(paletteRowsOfKind("insession")).toHaveLength(1);
    expect(paletteRowsOfKind("searchOlder")).toHaveLength(1);
    expect(paletteRowsOfKind("insession")[0]?.getAttribute("aria-selected")).toBe("true");
    await user.keyboard("{Enter}");
    expect(request.result.current).toMatchObject({ query: "recent", target: "p1", itemId: "i-recent" });

    // 5. Ordinary desktop Cmd-K also offers Search older messages when the session has unloaded older history.
    act(() => openPalette());
    await user.type(screen.getByRole("combobox"), "archived-needle");
    expect(paletteRowsOfKind("searchOlder")).toHaveLength(1);
  } finally {
    act(() => threadsStore.getState().releaseThread("ref_a"));
  }
});

test('openSearchPalette treats bare "?" as a literal search query while keeping /help and desktop Cmd-K "?" help', async () => {
  const user = userEvent.setup();
  scriptSearch({ live: [], past: [] });
  focusSession("ref_a", {
    turns: [turn([item("i-question", "Ready to deploy to staging?")])],
  });
  const request = renderHook(() => useFindRequest("ref_a", "p1"));

  render(
    <NeedsYouProvider>
      <CommandPalette />
    </NeedsYouProvider>,
  );

  // 1. Mobile Search treats bare "?" as a literal transcript search instead of opening shortcut help.
  act(() => openSearchPalette());
  await user.type(screen.getByRole("combobox"), "?");
  expect(paletteSection("help")).toBeNull();
  expect(paletteRowsOfKind("insession")).toHaveLength(1);
  expect(paletteRowsOfKind("insession")[0]?.getAttribute("aria-selected")).toBe("true");
  await user.keyboard("{Enter}");
  expect(screen.queryByRole("dialog")).toBeNull();
  expect(request.result.current).toMatchObject({ query: "?", target: "p1", itemId: "i-question" });

  // 2. /help still opens keyboard shortcuts from mobile Search.
  act(() => openSearchPalette());
  await user.type(screen.getByRole("combobox"), "/help");
  await user.keyboard("{Enter}");
  expect(paletteSection("help")).not.toBeNull();

  // 3. Desktop Cmd-K preserves the bare "?" shortcut-help gesture.
  act(() => openPalette());
  await user.type(screen.getByRole("combobox"), "?");
  expect(paletteSection("help")).not.toBeNull();
});

test("openSearchPalette skips indirect grouping anchors for default selection while keeping them selectable and preserving desktop Cmd-K default", async () => {
  const user = userEvent.setup();
  scriptSearch({
    live: [],
    past: [
      {
        id: "sub1",
        ref: "local:sub1",
        title: "delegate frobnitz",
        project: "proj",
        state: "ended",
        age: "2h",
        topLevel: { id: "root1", ref: "local:root1", title: "Alpha root", state: "ended", age: "3h" },
      },
    ],
  });
  focusSession("ref_a", {
    turns: [turn([item("i-plain", "unrelated loaded turn")])],
  });

  render(
    <NeedsYouProvider>
      <CommandPalette />
    </NeedsYouProvider>,
  );

  // 1. Mobile Search skips the synthesized indirect parent row and selects the matching subagent.
  act(() => openSearchPalette());
  await user.type(screen.getByRole("combobox"), "frobnitz");
  await waitFor(() => expect(paletteRowsOfKind("past")).toHaveLength(2));
  const mobileRows = paletteRowsOfKind("past");
  expect(mobileRows[0]?.getAttribute("aria-selected")).toBe("false");
  expect(mobileRows[1]?.getAttribute("aria-selected")).toBe("true");
  await user.keyboard("{Enter}");
  expect(decodeURIComponent(window.location.pathname)).toBe("/s/local:sub1");

  // 2. The indirect parent row remains visible and explicitly clickable.
  window.history.replaceState({}, "", "/s/ref_a");
  act(() => openSearchPalette());
  await user.type(screen.getByRole("combobox"), "frobnitz");
  await waitFor(() => expect(paletteRowsOfKind("past")).toHaveLength(2));
  await user.click(paletteRowsOfKind("past")[0] as HTMLElement);
  expect(decodeURIComponent(window.location.pathname)).toBe("/s/local:root1");

  // 3. Desktop Cmd-K preserves its existing default selection (first non-command row).
  window.history.replaceState({}, "", "/s/ref_a");
  act(() => openPalette());
  await user.type(screen.getByRole("combobox"), "frobnitz");
  await waitFor(() => expect(paletteRowsOfKind("past")).toHaveLength(2));
  expect(paletteRowsOfKind("past")[0]?.getAttribute("aria-selected")).toBe("true");
});

test("openSearchPalette updates In session results when the focused session transcript arrives after the query settles", async () => {
  const user = userEvent.setup();
  const fake = new FakeClient("ready");
  fake.on("evener/search", () => ({ live: [], past: [] }));
  connectionStore.getState().connect(fake);

  // Focus a session whose transcript has not loaded into threadsStore yet.
  workspaceStore.setState({
    panes: [{ id: "p1", type: "session", params: { ref: "ref_a" }, slot: "main" }],
    focusedPaneId: "p1",
  });
  const request = renderHook(() => useFindRequest("ref_a", "p1"));

  render(
    <NeedsYouProvider>
      <CommandPalette />
    </NeedsYouProvider>,
  );

  act(() => openSearchPalette());
  await user.type(screen.getByRole("combobox"), "late arrival phrase");
  await waitFor(() => expect(fake.calls.some((call) => call.method === "evener/search")).toBe(true));
  expect(paletteRowsOfKind("insession")).toHaveLength(0);

  // Transcript arrives with no olderCursor and no plugin inventory change.
  act(() => {
    threadsStore.setState({
      threads: new Map([
        [
          "ref_a",
          testModel({
            ref: "ref_a",
            turns: [turn([item("i-late", "Found the late arrival phrase in this ended session")])],
          }),
        ],
      ]),
    });
  });

  // In session hit appears without another keystroke and Enter lands on it.
  await waitFor(() => expect(paletteRowsOfKind("insession")).toHaveLength(1));
  expect(paletteRowsOfKind("insession")[0]?.getAttribute("aria-selected")).toBe("true");
  await user.keyboard("{Enter}");
  expect(screen.queryByRole("dialog")).toBeNull();
  expect(request.result.current).toMatchObject({ query: "late arrival phrase", target: "p1", itemId: "i-late" });
});

test("openSearchPalette drops stale remote search rows while a replacement query is pending and keeps local transcript matches", async () => {
  const user = userEvent.setup();
  const fake = new FakeClient("ready");
  const pending: Array<(resp: SearchResponse) => void> = [];
  fake.on("evener/search", ({ query }) => {
    if (query === "Release checklist") {
      return {
        live: [
          { id: "rel1", ref: "local:rel1", title: "Release checklist", project: "proj", state: "active", age: "now" },
        ],
        past: [],
      };
    }
    return new Promise<SearchResponse>((resolve) => {
      pending.push(resolve);
    });
  });
  connectionStore.getState().connect(fake);
  window.history.replaceState({}, "", "/");

  render(
    <NeedsYouProvider>
      <CommandPalette />
    </NeedsYouProvider>,
  );

  // 1. From Welcome, search for an existing Live session and wait for its result to appear.
  act(() => openSearchPalette());
  const input = screen.getByRole("combobox");
  await user.type(input, "Release checklist");
  await waitFor(() => expect(paletteRowsOfKind("live")).toHaveLength(1));

  // 2. Replace directly with an unmatched path (select-all + replace, without passing through "")
  //    and press Enter while the new search is debouncing/pending.
  fireEvent.change(input, { target: { value: "/tmp/build.log" } });
  expect(paletteRowsOfKind("live")).toHaveLength(0);
  await user.keyboard("{Enter}");
  expect(screen.getByRole("dialog")).toBeTruthy();
  expect(window.location.pathname).toBe("/");

  // 3. Inside a session, local In session hits stay immediately selectable while remote search is pending.
  focusSession("ref_a", {
    turns: [turn([item("i-log", "Inspect /tmp/build.log before shipping")])],
  });
  const request = renderHook(() => useFindRequest("ref_a", "p1"));
  act(() => openSearchPalette());
  const sessionInput = screen.getByRole("combobox");
  await user.type(sessionInput, "Release checklist");
  await waitFor(() => expect(paletteRowsOfKind("live")).toHaveLength(1));
  fireEvent.change(sessionInput, { target: { value: "/tmp/build.log" } });
  expect(paletteRowsOfKind("live")).toHaveLength(0);
  expect(paletteRowsOfKind("insession")).toHaveLength(1);
  expect(paletteRowsOfKind("insession")[0]?.getAttribute("aria-selected")).toBe("true");
  await user.keyboard("{Enter}");
  expect(screen.queryByRole("dialog")).toBeNull();
  expect(request.result.current).toMatchObject({ query: "/tmp/build.log", target: "p1", itemId: "i-log" });

  // Settle any pending promise cleanly before teardown.
  for (const resolve of pending) resolve({ live: [], past: [] });
});

test("commandErrorMessage falls back to String(err) for non-Error, non-hub-launch values", () => {
  expect(commandErrorMessage("plain string error")).toBe("plain string error");
  expect(commandErrorMessage(42)).toBe("42");
  // Empty values share one non-empty default, so the error strip never renders blank.
  const fallback = commandErrorMessage(null);
  expect(fallback.trim()).not.toBe("");
  expect(commandErrorMessage(undefined)).toBe(fallback);
  expect(commandErrorMessage("  ")).toBe(fallback);
});

test("commandErrorMessage uses err.message for Error instances", () => {
  expect(commandErrorMessage(new Error("boom"))).toBe("boom");
});

test("Shift+Enter on an in-session search result closes the palette without navigating", async () => {
  const user = userEvent.setup();
  const anchors = captureNewTabs();
  scriptSearch({ live: [], past: [] });
  focusSession("ref_a", { olderFrontier: "none", turns: [turn([item("i1", "search term found here")])] });

  render(
    <NeedsYouProvider>
      <CommandPalette />
    </NeedsYouProvider>,
  );
  act(() => openPalette());
  await user.type(screen.getByRole("combobox"), "search");

  await waitFor(() => expect(paletteRowsOfKind("insession")).toHaveLength(1));
  await user.keyboard("{ArrowDown}{Shift>}{Enter}{/Shift}");

  expect(screen.queryByRole("dialog")).toBeNull();
  expect(window.location.pathname).toBe("/");
  expect(anchors).toHaveLength(0);
});

test("choosing an in-session result hands its words and its item to the session's Find", async () => {
  const user = userEvent.setup();
  scriptSearch({ live: [], past: [] });
  focusSession("ref_a", {
    olderFrontier: "none",
    turns: [turn([item("i1", "nothing here"), item("i2", "search term found here")])],
  });
  const paneId = workspaceStore.getState().focusedPaneId ?? "";
  const request = renderHook(() => useFindRequest("ref_a", paneId));
  expect(request.result.current).toBeUndefined();

  render(
    <NeedsYouProvider>
      <CommandPalette />
    </NeedsYouProvider>,
  );
  act(() => openPalette());
  await user.type(screen.getByRole("combobox"), " Search  term ");
  await waitFor(() => expect(paletteRowsOfKind("insession")).toHaveLength(1));
  await user.keyboard("{ArrowDown}{Enter}");

  expect(screen.queryByRole("dialog")).toBeNull();
  expect(request.result.current).toMatchObject({ query: "Search  term", itemId: "i2" });
  // Another session's Find is not asked.
  expect(renderHook(() => useFindRequest("ref_b", paneId)).result.current).toBeUndefined();
});

test("choosing an in-session result from a companion pane brings up the conversation to show Find in", async () => {
  const user = userEvent.setup();
  scriptSearch({ live: [], past: [] });
  focusSession("ref_a", {
    olderFrontier: "none",
    turns: [turn([{ ...item("i1", "search term here"), type: "agentMessage" }])],
  });
  // Only the tasks pane is open: no conversation is mounted to take the ask.
  workspaceStore.setState({
    panes: [{ id: "tasks", type: "sessionTasks", params: { ref: "ref_a" }, slot: "main" }],
    focusedPaneId: "tasks",
  });
  render(
    <NeedsYouProvider>
      <CommandPalette />
    </NeedsYouProvider>,
  );
  act(() => openPalette());
  await user.type(screen.getByRole("combobox"), "search term");
  await waitFor(() => expect(paletteRowsOfKind("insession")).toHaveLength(1));
  await user.keyboard("{ArrowDown}{Enter}");

  const conversation = workspaceStore.getState().panes.find((pane) => pane.type === "session");
  expect(conversation).toBeDefined();
  expect(workspaceStore.getState().focusedPaneId).toBe(conversation?.id);
  const asked = renderHook(() => useFindRequest("ref_a", conversation?.id ?? ""));
  expect(asked.result.current).toMatchObject({ query: "search term", itemId: "i1" });
});

test("an in-session row Find cannot land on is listed and only closes the palette", async () => {
  const user = userEvent.setup();
  scriptSearch({ live: [], past: [] });
  // The palette reads a plain `text` for any item, but the transcript renders
  // no row for a wire entry type it has no renderer for, so Find cannot land
  // on the hit and the palette only closes.
  const notice: ItemModel = { ...item("n1", "search term in text"), type: "checkpoint" };
  focusSession("ref_a", { olderFrontier: "none", turns: [turn([notice])] });
  const paneId = workspaceStore.getState().focusedPaneId ?? "";
  const request = renderHook(() => useFindRequest("ref_a", paneId));

  render(
    <NeedsYouProvider>
      <CommandPalette />
    </NeedsYouProvider>,
  );
  act(() => openPalette());
  await user.type(screen.getByRole("combobox"), "search term");
  await waitFor(() => expect(paletteRowsOfKind("insession")).toHaveLength(1));
  await user.keyboard("{ArrowDown}{Enter}");

  expect(screen.queryByRole("dialog")).toBeNull();
  expect(request.result.current).toBeUndefined();
});

test("Enter on a plain query prefers the first session hit over the leading command", async () => {
  const user = userEvent.setup();
  scriptSearch({ live: [], past: [] });
  focusSession("ref_a", { olderFrontier: "none", turns: [turn([item("i1", "set term found here")])] });

  render(
    <NeedsYouProvider>
      <CommandPalette />
    </NeedsYouProvider>,
  );
  act(() => openPalette());
  await user.type(screen.getByRole("combobox"), "set");
  await waitFor(() => expect(paletteRowsOfKind("insession")).toHaveLength(1));

  await user.keyboard("{Enter}");
  await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
  expect(window.location.pathname).toBe("/");
});

test("ArrowUp to a leading command runs the highlighted command", async () => {
  const user = userEvent.setup();
  scriptSearch({ live: [], past: [] });
  focusSession("ref_a", { olderFrontier: "none", turns: [turn([item("i1", "set term found here")])] });

  render(
    <NeedsYouProvider>
      <CommandPalette />
    </NeedsYouProvider>,
  );
  act(() => openPalette());
  await user.type(screen.getByRole("combobox"), "set");
  await waitFor(() => expect(paletteRowsOfKind("insession")).toHaveLength(1));

  await user.keyboard("{ArrowUp}{Enter}");
  await waitFor(() => expect(window.location.pathname).toBe("/settings"));
});

test("arrow-down then Enter on the handoff row hands off to the composer", async () => {
  const user = userEvent.setup();
  focusSession("ref_a", { olderFrontier: "none" });

  render(
    <NeedsYouProvider>
      <CommandPalette />
    </NeedsYouProvider>,
  );
  act(() => openPalette("/interrupt"));

  // Arrow down to the handoff row (index 0 is the handoff row)
  await user.keyboard("{ArrowDown}{Enter}");

  const { result: insert } = renderHook(() => useQuoteInsertRequest("ref_a"));
  expect(insert.current?.text).toBe("/interrupt ");
  expect(screen.queryByRole("dialog")).toBeNull();
});

test("arrow-down onto the first command in command-filter runs it instead of sending raw text", async () => {
  const user = userEvent.setup();
  focusSession("ref_a", { olderFrontier: "none" });
  const send = vi.spyOn(threadsStore.getState(), "send");

  render(
    <NeedsYouProvider>
      <CommandPalette />
    </NeedsYouProvider>,
  );
  act(() => openPalette("/e"));
  await user.keyboard("{ArrowDown}{Enter}");

  expect(send).not.toHaveBeenCalled();
  await waitFor(() => {
    const closed = screen.queryByRole("dialog") === null;
    const argsPill = screen.queryByRole("button", { name: "back to command list" });
    expect(closed || argsPill !== null).toBe(true);
  });
});

test("Enter runs a command matched by its full title above a handoff row", async () => {
  const user = userEvent.setup();
  focusSession("ref_a", { olderFrontier: "none" });

  render(
    <NeedsYouProvider>
      <CommandPalette />
    </NeedsYouProvider>,
  );
  act(() => openPalette("/go to dashboard"));
  await user.keyboard("{Enter}");

  await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
  const { result: insert } = renderHook(() => useQuoteInsertRequest("ref_a"));
  expect(insert.current?.text).toBeUndefined();
});

test("Enter on a bare slash does not run the highlighted row", async () => {
  const user = userEvent.setup();
  focusSession("ref_a", { olderFrontier: "none" });

  render(
    <NeedsYouProvider>
      <CommandPalette />
    </NeedsYouProvider>,
  );
  act(() => openPalette("/"));
  await user.keyboard("{Enter}");

  expect(screen.getByRole("dialog")).toBeTruthy();
});

test("/search command clears to search mode", async () => {
  const user = userEvent.setup();
  render(
    <NeedsYouProvider>
      <CommandPalette />
    </NeedsYouProvider>,
  );
  act(() => openPalette("/"));

  await user.click(screen.getByRole("option", { name: /Search sessions/ }));

  // Should stay open (stayOpen) and be in search mode
  expect(screen.getByRole("dialog")).toBeTruthy();
  expect(screen.getByRole("combobox").getAttribute("placeholder")).toMatch(/search/i);
});

test("/help command shows the help panel", async () => {
  const user = userEvent.setup();
  render(
    <NeedsYouProvider>
      <CommandPalette />
    </NeedsYouProvider>,
  );
  act(() => openPalette("/"));

  await user.click(screen.getByRole("option", { name: /Show keyboard shortcuts/ }));

  expect(paletteSection("help")).not.toBeNull();
  expect(helpChords().length).toBeGreaterThan(0);
});

test("openSearchPalette recognizes qualified /plugin:name catalog commands for composer handoff while keeping unmatched paths literal", async () => {
  const user = userEvent.setup();
  const fake = new FakeClient("ready");
  fake.on("evener/search", () => ({ live: [], past: [] }));
  connectionStore.getState().connect(fake);
  useCommandCatalog.setState({
    commands: [{ name: "review", source: "plugin", pluginName: "superpowers", description: "Review changes" }],
  });
  focusSession("ref_a", {
    diagnostics: { plugins: [{ name: "superpowers" }] },
    turns: [turn([item("i-plain", "ordinary message")])],
  });
  const insert = renderHook(() => useQuoteInsertRequest("ref_a", "p1"));

  render(
    <NeedsYouProvider>
      <CommandPalette />
    </NeedsYouProvider>,
  );

  // 1. Documented qualified /plugin:name form enters command-filter mode, shows handoff row, and inserts into composer.
  act(() => openSearchPalette());
  await user.type(screen.getByRole("combobox"), "/superpowers:review");
  expect(paletteRowsOfKind("handoff")).toHaveLength(1);
  await user.keyboard("{Enter}");
  expect(screen.queryByRole("dialog")).toBeNull();
  expect(insert.result.current?.text).toBe("/superpowers:review ");
  expect(fake.calls.some((call) => call.method === "turn/start")).toBe(false);
});

// A job notification whose matching phrase sits only in the clipped raw
// disclosure its row hides: Find can land on it, the palette's own scan cannot.
const clippedJobNotification: ItemModel = {
  id: "i-job",
  turnId: "t1",
  type: "steering",
  text: [
    '<job-notification job_id="j1" event="completed" job_type="shell" status="completed" reason="exit_zero" output_bytes="900" exit_code="0">',
    "Job j1 completed.",
    "excerpt:",
    "clipped-secret-phrase-only-in-raw-disclosure",
    "tail-output-padding ".repeat(40),
    "</job-notification>",
  ].join("\n"),
};

test("openSearchPalette offers Find in session for a clipped job-notification excerpt in a fully loaded session while keeping truly unmatched queries open", async () => {
  const user = userEvent.setup();
  scriptSearch({ live: [], past: [] });
  focusSession("ref_a", {
    // Fully loaded session: no olderCursor.
    turns: [turn([clippedJobNotification])],
  });
  const request = renderHook(() => useFindRequest("ref_a", "p1"));

  render(
    <NeedsYouProvider>
      <CommandPalette />
    </NeedsYouProvider>,
  );

  // 1. Phrase hidden only in the clipped notification's raw disclosure surfaces Find in session and hands off on Enter.
  act(() => openSearchPalette());
  await user.type(screen.getByRole("combobox"), "clipped-secret-phrase");
  expect(paletteRowsOfKind("insession")).toHaveLength(0);
  expect(paletteRowsOfKind("findInSession")).toHaveLength(1);
  expect(paletteRowsOfKind("findInSession")[0]?.getAttribute("aria-selected")).toBe("true");
  await user.keyboard("{Enter}");
  expect(screen.queryByRole("dialog")).toBeNull();
  expect(request.result.current).toMatchObject({ query: "clipped-secret-phrase", target: "p1" });

  // 2. Truly unmatched query in a fully loaded session does not inject Find in session and keeps the palette open.
  act(() => openSearchPalette());
  await user.type(screen.getByRole("combobox"), "absent-phrase");
  expect(paletteRowsOfKind("insession")).toHaveLength(0);
  expect(paletteRowsOfKind("findInSession")).toHaveLength(0);
  await user.keyboard("{Enter}");
  expect(screen.getByRole("dialog")).toBeTruthy();
});

test("a quoted search offers Find in session for a match only the raw text holds, and hands Find the words", async () => {
  const user = userEvent.setup();
  scriptSearch({ live: [], past: [] });
  focusSession("ref_a", { turns: [turn([clippedJobNotification])] });
  const request = renderHook(() => useFindRequest("ref_a", "p1"));

  render(
    <NeedsYouProvider>
      <CommandPalette />
    </NeedsYouProvider>,
  );

  act(() => openSearchPalette());
  await user.type(screen.getByRole("combobox"), '"clipped-secret-phrase"');
  expect(paletteRowsOfKind("insession")).toHaveLength(0);
  expect(paletteRowsOfKind("findInSession")).toHaveLength(1);
  await user.keyboard("{Enter}");
  expect(screen.queryByRole("dialog")).toBeNull();
  expect(request.result.current).toMatchObject({ query: "clipped-secret-phrase", target: "p1" });
});

test("preserves an explicitly selected In session row across streaming assistant updates while the query is unchanged", async () => {
  const user = userEvent.setup();
  scriptSearch({ live: [], past: [] });
  const initialTurns = [
    turn([item("i-1", "First needle occurrence"), item("i-2", "Second needle occurrence")]),
    { id: "t2", status: "inProgress" as const, items: [item("i-stream", "Streaming reply so far")] },
  ];
  focusSession("ref_a", { turns: initialTurns });
  const request = renderHook(() => useFindRequest("ref_a", "p1"));

  render(
    <NeedsYouProvider>
      <CommandPalette />
    </NeedsYouProvider>,
  );

  act(() => openSearchPalette());
  await user.type(screen.getByRole("combobox"), "needle");
  expect(paletteRowsOfKind("insession")).toHaveLength(2);
  expect(paletteRowsOfKind("insession")[0]?.getAttribute("aria-selected")).toBe("true");

  // Explicitly arrow to the second transcript match.
  await user.keyboard("{ArrowDown}");
  expect(paletteRowsOfKind("insession")[1]?.getAttribute("aria-selected")).toBe("true");

  // Assistant streams a new delta, rebuilding the view via activeThread while query stays "needle".
  act(() => {
    threadsStore.setState({
      threads: new Map([
        [
          "ref_a",
          testModel({
            ref: "ref_a",
            turns: [
              turn([item("i-1", "First needle occurrence"), item("i-2", "Second needle occurrence")]),
              { id: "t2", status: "inProgress", items: [item("i-stream", "Streaming reply so far plus more tokens")] },
            ],
          }),
        ],
      ]),
    });
  });

  // Selection stays on the second match, so Enter lands on i-2 instead of resetting to i-1.
  expect(paletteRowsOfKind("insession")[1]?.getAttribute("aria-selected")).toBe("true");
  await user.keyboard("{Enter}");
  expect(screen.queryByRole("dialog")).toBeNull();
  expect(request.result.current).toMatchObject({ query: "needle", target: "p1", itemId: "i-2" });
});

test("openSearchPalette defers implicit command selection while hub search is pending while keeping loaded hits, explicit picks, and Cmd-K immediate", async () => {
  const user = userEvent.setup();
  const fake = new FakeClient("ready");
  const pending: Array<(resp: SearchResponse) => void> = [];
  fake.on(
    "evener/search",
    () =>
      new Promise<SearchResponse>((resolve) => {
        pending.push(resolve);
      }),
  );
  connectionStore.getState().connect(fake);
  window.history.replaceState({}, "", "/");

  render(
    <NeedsYouProvider>
      <CommandPalette />
    </NeedsYouProvider>,
  );

  // 1. From Welcome, submitting "settings" while hub search is still pending leaves the palette open
  //    instead of firing the exact Settings command before "Settings review" arrives.
  act(() => openSearchPalette());
  await user.type(screen.getByRole("combobox"), "settings");
  expect(paletteRowsOfKind("command").length).toBeGreaterThan(0);
  expect(paletteRowsOfKind("command")[0]?.getAttribute("aria-selected")).toBe("false");
  await user.keyboard("{Enter}");
  expect(screen.getByRole("dialog")).toBeTruthy();
  expect(window.location.pathname).toBe("/");

  // Once the hub search settles with "Settings review", Enter opens the session match.
  await waitFor(() => expect(pending.length).toBeGreaterThan(0));
  act(() => {
    pending.shift()?.({
      live: [{ id: "set1", ref: "local:set1", title: "Settings review", project: "proj", state: "active", age: "now" }],
      past: [],
    });
  });
  await waitFor(() => expect(paletteRowsOfKind("live")).toHaveLength(1));
  expect(paletteRowsOfKind("live")[0]?.getAttribute("aria-selected")).toBe("true");
  await user.keyboard("{Enter}");
  expect(screen.queryByRole("dialog")).toBeNull();
  expect(decodeURIComponent(window.location.pathname)).toBe("/s/local:set1");

  // 2. While a hub search is pending, an explicitly arrow-chosen command still runs immediately.
  window.history.replaceState({}, "", "/");
  act(() => openSearchPalette());
  await user.type(screen.getByRole("combobox"), "settings");
  expect(paletteRowsOfKind("command")[0]?.getAttribute("aria-selected")).toBe("false");
  await user.keyboard("{ArrowDown}");
  expect(paletteRowsOfKind("command")[0]?.getAttribute("aria-selected")).toBe("true");
  await user.keyboard("{Enter}");
  await waitFor(() => expect(window.location.pathname).toBe("/settings"));

  // 3. Loaded transcript matches still activate immediately without waiting on hub search.
  focusSession("ref_a", {
    turns: [turn([item("i-set", "Check the settings panel")])],
  });
  const request = renderHook(() => useFindRequest("ref_a", "p1"));
  window.history.replaceState({}, "", "/s/ref_a");
  act(() => openSearchPalette());
  await user.type(screen.getByRole("combobox"), "settings");
  expect(paletteRowsOfKind("insession")).toHaveLength(1);
  expect(paletteRowsOfKind("insession")[0]?.getAttribute("aria-selected")).toBe("true");
  await user.keyboard("{Enter}");
  expect(screen.queryByRole("dialog")).toBeNull();
  expect(request.result.current).toMatchObject({ query: "settings", target: "p1", itemId: "i-set" });

  // 4. Desktop Cmd-K preserves immediate exact-command selection even while hub search is pending.
  window.history.replaceState({}, "", "/");
  act(() => openPalette());
  await user.type(screen.getByRole("combobox"), "settings");
  expect(paletteRowsOfKind("command")[0]?.getAttribute("aria-selected")).toBe("true");
  await user.keyboard("{Enter}");
  await waitFor(() => expect(window.location.pathname).toBe("/settings"));

  for (const resolve of pending) resolve({ live: [], past: [] });
});
