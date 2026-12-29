import type {
  SessionActivityContext,
  SessionActivityScope,
  SessionActivitySummary,
  ThreadReadResponse,
} from "@evener/appwire-client";
import { deferred } from "@evener/appwire-client/testing/deferred";
import { activityChangedNotification } from "@evener/appwire-client/testing/notifications";
import { act, cleanup, fireEvent, render, renderHook, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeEach, expect, test, vi } from "vitest";
import { keybindingsRegistry } from "../../keybindings/appRegistry";
import { MotionProvider } from "../../motion";
import { ActivitySidebar } from "../../shell/activitybar/ActivitySidebar";
import { ActivityBoundaryObserver } from "../../shell/activitybar/activityPagingTestUtils";
import { activitySidebarStore, resetActivitySidebarStoreForTests } from "../../shell/activitybar/activitySidebarStore";
import { chromeStore } from "../../shell/chromeStore";
import { ClientProvider } from "../../shell/clientContext";
import { conversationPaneLifetime } from "../../shell/paneLifetime";
import { resetWorkspaceStoreForTests, selectAgentColumn, workspaceStore } from "../../shell/workspace";
import { installLocalStorage, MemoryStorage } from "../../storageTestUtils";
import { connectionStore, resetConnectionStoreForTests } from "../../stores/connection";
import { prefsStore } from "../../stores/prefs";
import { activityDelegate, activitySummary, activityThread } from "../../stores/sessionActivityTestUtils";
import { resetThreadsStoreForTests } from "../../stores/threads";
import { resetTranscriptDisplayStoreForTests, transcriptDisplayStore } from "../../stores/transcriptDisplay";
import { resetDisclosureStoreForTests } from "../../widgets/disclosure/disclosureStore";
import { emptyStateReasons } from "../../widgets/emptystate/emptyStateTestUtils";
import { getToasts, pushToast, resetToastStoreForTests } from "../../widgets/toast/store";
import { useAttachments } from "../session/composer/attachments/useAttachments";
import { readComposerDraft } from "../session/composer/draft";
import { installControlledImageEncoding } from "../session/testing/imageEncoding";
import { installMobileViewport } from "../session/testing/mobileViewport";
import { enterAgentCascade } from "./actions";
import { cascadeClient, cascadeContext, cascadeScope } from "./cascadeTestUtils";
import type { SessionZoomParams } from "./intent";
import Zoom from "./Zoom";
import "./index";

beforeEach(() => {
  installLocalStorage(new MemoryStorage());
  resetWorkspaceStoreForTests();
  resetActivitySidebarStoreForTests();
  resetThreadsStoreForTests();
  resetDisclosureStoreForTests();
  resetToastStoreForTests();
});
afterEach(() => {
  cleanup();
  resetWorkspaceStoreForTests();
  resetActivitySidebarStoreForTests();
  resetConnectionStoreForTests();
  resetThreadsStoreForTests();
  resetDisclosureStoreForTests();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

function fixture(contextOverride: (ref: string) => SessionActivityContext | undefined = () => undefined) {
  const context = (ref: string) =>
    contextOverride(ref) ??
    cascadeContext(ref, ref === "grandchild" || ref === "sibling" ? ["root", "child"] : ref === "root" ? [] : ["root"]);
  const client = cascadeClient(context);
  const delegatesPage = (ref: string, scope: SessionActivityScope = "session") => ({
    context: context(ref),
    scope,
    delegates: [
      activityDelegate({
        ownerRef: ref,
        childRef: "sibling",
        delegateId: "edge-sibling",
        name: `${ref} direct child`,
      }),
    ],
    page: { complete: true, issues: [] },
  });
  client.on("evener/thread/delegates/list", ({ ref, scope }) => delegatesPage(ref, scope));
  const params: SessionZoomParams = {
    ref: "grandchild",
    source: { type: "session", params: { ref: "root" } },
    edges: [
      { ownerRef: "root", childRef: "child", delegateId: "edge-child" },
      { ownerRef: "child", childRef: "grandchild", delegateId: "edge-grandchild" },
    ],
  };
  workspaceStore.setState({
    panes: [{ id: "cascade", type: "sessionZoom", slot: "main", params }],
    focusedPaneId: "cascade",
  });
  connectionStore.getState().connect(client);
  const contents = (cascade = true) => (
    <ClientProvider client={client}>
      <MotionProvider>
        {cascade && <Zoom paneId="cascade" params={params} focused />}
        <ActivitySidebar mobile={transcriptDisplayStore.getState().viewport === "mobile"} />
      </MotionProvider>
    </ClientProvider>
  );
  return {
    client,
    context,
    delegatesPage,
    contents,
    mount() {
      return render(contents());
    },
  };
}
function scope(ref: string) {
  return within(cascadeScope(ref));
}
// The column embeds the live conversation, so its composer's textbox is the
// readiness signal the removed "Open conversation" button used to carry.
async function conversationMounted(ref: string) {
  await scope(ref).findByRole("textbox", { name: /^message$/i });
}
async function openPeek(ref: string, tab = "Agents") {
  const trigger = await scope(ref).findByRole("button", { name: new RegExp(`^${tab},.* - peek at ${ref}$`) });
  await act(async () => fireEvent.click(trigger));
  return screen.findByTestId("activity-peek");
}
function leaf() {
  const pane = workspaceStore.getState().panes.find((record) => record.id === "cascade");
  if (!pane) throw new Error("Missing cascade pane");
  return (pane.params as SessionZoomParams).ref;
}

function installMobileCascadeViewport(): () => void {
  const restoreMedia = installMobileViewport();
  transcriptDisplayStore.getState().setViewport("mobile");
  return () => {
    restoreMedia();
    resetTranscriptDisplayStoreForTests();
  };
}

async function expectFourPeeks(controls: ReturnType<typeof scope>, ref: string, orientation: "row" | "column") {
  for (const category of ["Agents", "Jobs", "Watches", "Tasks"]) {
    expect(controls.getByRole("button", { name: new RegExp(`^${category},.* - peek at ${ref}$`) })).toBeTruthy();
  }
  expect(controls.queryByRole("button", { name: `About - peek at ${ref}` })).toBeNull();
  const triggers = controls.getAllByRole("button", { name: new RegExp(` - peek at ${ref}$`) });
  expect(triggers).toHaveLength(4);
  for (const trigger of triggers) {
    expect(trigger.getAttribute("aria-haspopup")).toBe("dialog");
    expect(trigger.getAttribute("aria-expanded")).toBe("false");
    expect(trigger.dataset.orientation).toBe(orientation);
    expect(trigger.dataset.compact).toBe("true");
  }
  const tasksTrigger = controls.getByRole("button", { name: new RegExp(`^Tasks,.* - peek at ${ref}$`) });
  await act(async () => fireEvent.click(tasksTrigger));
  const peek = await screen.findByTestId("activity-peek");
  expect(tasksTrigger.getAttribute("aria-expanded")).toBe("true");
  expect(within(peek).getByRole("dialog", { name: `Tasks for Subagent` })).toBeTruthy();
  await waitFor(() => expect(emptyStateReasons(peek)).toContain("empty"));
  await act(async () => fireEvent.click(within(peek).getByRole("button", { name: "Close activity peek" })));
  await waitFor(() => expect(screen.queryByTestId("activity-peek")).toBeNull());
  expect(tasksTrigger.getAttribute("aria-expanded")).toBe("false");
}

test("desktop folds ancestors into one keyboard target each and keeps activity in the selected footer", async () => {
  const { mount } = fixture();
  mount();
  await conversationMounted("grandchild");
  expect(scope("child").getAllByRole("button")).toHaveLength(1);
  expect(screen.queryByTestId("cascade-activity-controls")).toBeNull();
  const bar = within(screen.getByTestId("statusbar"));
  for (const category of ["Agents", "Jobs", "Watches"])
    expect(bar.getByRole("button", { name: new RegExp(`^${category},`) })).toBeTruthy();
});
test("mobile cascade column keeps About out of its four activity peeks", async ({ onTestFinished }) => {
  onTestFinished(installMobileCascadeViewport());
  const { client, mount } = fixture();
  client.on("evener/tasks/list", () => ({ data: [] }));
  mount();
  await conversationMounted("grandchild");
  expect(screen.getAllByTestId("cascade-column").map((column) => column.getAttribute("data-scope-ref"))).toEqual([
    "grandchild",
  ]);
  expect(screen.queryByTestId("statusbar")).toBeNull();
  await expectFourPeeks(scope("grandchild"), "grandchild", "row");
});

test.each(["success", "failure"] as const)(
  "a pending source encode %s cannot change a same-ID restored cascade source",
  async (outcome) => {
    const encoding = installControlledImageEncoding();
    const { mount } = fixture();
    const view = mount();
    await conversationMounted("grandchild");
    const old = workspaceStore.getState().panes[0];
    if (!old) throw new Error("Missing original cascade");
    const lifetime = conversationPaneLifetime(old);
    const source = lifetime.composer;
    if (!source) throw new Error("Missing original source");
    const attachments = renderHook(() => useAttachments(source.editor, source.attachments));
    act(() =>
      attachments.result.current.ingestFiles(
        [new File([new Uint8Array([1, 2, 3])], "original.png", { type: "image/png" })],
        (message) => pushToast("error", message),
      ),
    );
    expect(source.attachments.getState().items[0]?.pending).toBe(true);
    const generation = source.attachments.getState().generationRef.current;
    attachments.unmount();
    view.unmount();
    resetWorkspaceStoreForTests();
    const restored = { ...old, params: { ...(old.params as SessionZoomParams) } };
    workspaceStore.setState({ panes: [restored], focusedPaneId: restored.id });
    const replacement = conversationPaneLifetime(restored);
    const replacementSource = replacement.composer;
    if (!replacementSource) throw new Error("Missing restored source");
    const text = "new original [image 1]";
    replacementSource.editor.write(text, text.length);
    mount();
    await conversationMounted("grandchild");
    await act(async () => {
      if (outcome === "success") await encoding.resolve();
      else await encoding.reject();
    });
    expect(lifetime.alive).toBe(false);
    expect(replacement.serial).not.toBe(lifetime.serial);
    expect(source.attachments.getState().generationRef.current).toBeGreaterThan(generation);
    expect(source.attachments.getState().items).toEqual([]);
    expect(replacementSource.attachments.getState().items).toEqual([]);
    expect(readComposerDraft("root")).toEqual({ text, skillNames: [] });
    expect(replacementSource.getSnapshot().text).toBe(text);
    expect(workspaceStore.getState().panes[0]).toBe(restored);
    expect(getToasts()).toEqual([]);
  },
);

test("a closed spine keeps unknown runtime explicit without fetching its history, jobs or watches", async () => {
  const { client, mount } = fixture();
  const metadata = deferred<ThreadReadResponse>();
  client.on("thread/read", ({ ref, requestGeneration }) => {
    if (ref === "child") return metadata.promise;
    const response = activityThread(ref);
    return {
      ...response,
      requestGeneration,
      thread: { ...response.thread, id: `wire-${ref}`, sessionId: `session-${ref}`, name: ref, turns: [] },
    };
  });
  mount();
  try {
    await waitFor(() => expect(cascadeScope("child").querySelector('[data-runtime-state="unknown"]')).not.toBeNull());
    expect(scope("child").getAllByRole("button")).toHaveLength(1);
    expect(
      client.calls.filter(
        (call) => /\/jobs\/list|\/watches\/list/.test(call.method) && (call.params as { ref: string }).ref === "child",
      ),
    ).toHaveLength(0);
    expect(
      client.calls.filter(
        (call) =>
          call.method === "thread/read" &&
          (call.params as { ref: string; includeTurns?: boolean }).ref === "child" &&
          (call.params as { includeTurns?: boolean }).includeTurns !== false,
      ),
    ).toHaveLength(0);
  } finally {
    await act(async () =>
      metadata.resolve({
        ...activityThread("child"),
        thread: { ...activityThread("child").thread, id: "wire-child", sessionId: "session-child" },
      }),
    );
  }
});

test("a drill moves focus to the reader and late ancestry leaves it there", async () => {
  let fourthContext = { ...cascadeContext("fourth", []), ancestryKnown: false };
  const { client, context, mount } = fixture((ref) =>
    ref === "fourth" ? fourthContext : ref === "earlier" ? cascadeContext(ref, []) : undefined,
  );
  const authority = deferred<SessionActivitySummary>();
  client.on("evener/thread/activity/read", ({ ref, scope }) =>
    ref === "fourth" ? authority.promise : { ...activitySummary(ref, scope), context: context(ref) },
  );
  mount();
  await conversationMounted("grandchild");
  const focused = scope("child").getByRole("button", { name: /^Show / });
  focused.focus();
  act(() =>
    enterAgentCascade(
      activityDelegate({ ownerRef: "grandchild", childRef: "fourth", delegateId: "edge-fourth" }),
      "cascade",
    ),
  );
  const added = cascadeScope("fourth", "cascade-column");
  try {
    await waitFor(() => expect(document.activeElement).toBe(added));
  } finally {
    fourthContext = cascadeContext("fourth", ["earlier", "root", "child", "grandchild"]);
    await act(async () =>
      authority.resolve({
        ...activitySummary("fourth"),
        context: context("fourth"),
      }),
    );
  }
  const hydrated = cascadeScope("root", "cascade-spine");
  expect(hydrated.style.transform).not.toContain("48px");
  expect(document.activeElement).toBe(added);
});

test("a drill from the selected ancestor replaces its branch while preserving other panes", async () => {
  const { mount } = fixture();
  mount();
  await conversationMounted("grandchild");
  const other = { id: "other", type: "doc" as const, slot: "secondary" as const, params: { ref: "unrelated" } };
  act(() => workspaceStore.setState((state) => ({ panes: [...state.panes, other], focusedPaneId: other.id })));
  fireEvent.click(scope("child").getByRole("button", { name: /^Show / }));
  await conversationMounted("child");
  expect(leaf()).toBe("grandchild");
  act(() =>
    enterAgentCascade(
      activityDelegate({ ownerRef: "child", childRef: "sibling", delegateId: "edge-sibling" }),
      "cascade",
    ),
  );
  await conversationMounted("sibling");
  expect(leaf()).toBe("sibling");
  expect(workspaceStore.getState().panes[0]?.params).toMatchObject({
    edges: [
      { ownerRef: "root", childRef: "child" },
      { ownerRef: "child", childRef: "sibling" },
    ],
  });
  expect(workspaceStore.getState().panes.find((p) => p.id === other.id)).toBe(other);
});
test("phone Agents opens the root tree from a nested reader and keeps the leaf selected", async ({
  onTestFinished,
}) => {
  onTestFinished(installMobileCascadeViewport());
  const { client, mount } = fixture();
  activitySidebarStore.getState().openWith("agents");
  mount();
  await conversationMounted("grandchild");
  await waitFor(() =>
    expect(
      client.calls.some(
        (c) =>
          c.method === "evener/thread/delegates/list" &&
          (c.params as { ref: string }).ref === "root" &&
          (c.params as { scope: string }).scope === "subtree",
      ),
    ).toBe(true),
  );
  expect(leaf()).toBe("grandchild");
  expect(cascadeScope("grandchild", "cascade-column")).toBeTruthy();
});

test("closing a leaf peek releases only its collection while the same-ref sidebar still receives direct delegates", async ({
  onTestFinished,
}) => {
  onTestFinished(installMobileCascadeViewport());
  // A top-level reader shares its collection with the mobile tree.
  const { client, context, contents, mount } = fixture((ref) =>
    ref === "grandchild" ? cascadeContext(ref, []) : undefined,
  );
  activitySidebarStore.getState().openWith("agents");
  const { rerender } = mount();
  await within(await screen.findByTestId("activity-sidebar")).findByRole("button", {
    name: /grandchild direct child/,
  });
  const reads = () =>
    client.calls.filter(
      (call) => call.method === "evener/thread/delegates/list" && (call.params as { ref: string }).ref === "grandchild",
    ).length;
  const subtreeReads = () =>
    client.calls.filter(
      (call) =>
        call.method === "evener/thread/delegates/list" &&
        (call.params as { ref: string; scope?: string }).ref === "grandchild" &&
        (call.params as { scope?: string }).scope === "subtree",
    ).length;
  const beforePeek = reads();
  await openPeek("grandchild");
  expect(subtreeReads()).toBe(1);
  expect(reads()).toBe(beforePeek);
  await act(async () =>
    fireEvent.click(within(screen.getByTestId("activity-peek")).getByRole("button", { name: "Close activity peek" })),
  );
  client.on("evener/thread/delegates/list", ({ ref, scope }) => ({
    context: context(ref),
    scope: scope ?? "session",
    delegates: [activityDelegate({ ownerRef: ref, name: "Fresh sidebar row" })],
    page: { complete: true, issues: [] },
  }));
  act(() =>
    client.emitNotification(
      activityChangedNotification({ ref: "grandchild", threadId: "wire-grandchild", sessionId: "session-grandchild" }, [
        "delegates",
      ]),
    ),
  );
  await within(screen.getByTestId("activity-sidebar")).findByRole("button", { name: /Fresh sidebar row/ });
  expect(subtreeReads()).toBe(2);
  // The readable transcript also observes delegates. Remove that independent
  // reader before checking release of the sidebar's final collection demand.
  rerender(contents(false));
  await act(async () =>
    fireEvent.click(within(screen.getByTestId("activity-sidebar")).getByRole("tab", { name: /Jobs/ })),
  );
  const before = reads();
  act(() =>
    client.emitNotification(
      activityChangedNotification({ ref: "grandchild", threadId: "wire-grandchild", sessionId: "session-grandchild" }, [
        "delegates",
      ]),
    ),
  );
  await act(async () => Promise.resolve());
  expect(reads()).toBe(before);
});

test("an initially empty incomplete agent page retains its real continuation and scroll does not dismiss it", async ({
  onTestFinished,
}) => {
  onTestFinished(installMobileCascadeViewport());
  vi.stubGlobal("IntersectionObserver", ActivityBoundaryObserver);
  const { client, context, mount } = fixture();
  client.on("evener/thread/delegates/list", ({ ref, cursor, scope }) => ({
    context: context(ref),
    scope: scope ?? "session",
    delegates:
      cursor === "page-two"
        ? Array.from({ length: 20 }, (_, index) =>
            activityDelegate({ ownerRef: ref, delegateId: `page-${index}`, name: `Direct page row ${index}` }),
          )
        : cursor === "page-three"
          ? [activityDelegate({ ownerRef: ref, delegateId: "page-20", name: "Direct page row 20" })]
          : [],
    page: {
      complete: cursor === "page-three",
      issues: [],
      ...(cursor !== "page-three" ? { nextCursor: cursor ? "page-three" : "page-two" } : {}),
    },
  }));
  mount();
  await conversationMounted("grandchild");
  const peek = await openPeek("grandchild");
  await within(peek).findByRole("button", { name: /Direct page row 19/ });
  expect(within(peek).getAllByRole("button", { name: /Direct page row/ })).toHaveLength(20);
  const reads = () =>
    client.calls
      .filter(
        (call) =>
          call.method === "evener/thread/delegates/list" &&
          (call.params as { ref: string }).ref === "grandchild" &&
          (call.params as { scope: string }).scope === "subtree",
      )
      .map((call) => call.params);
  expect(reads()).toEqual([
    { ref: "grandchild", scope: "subtree" },
    { ref: "grandchild", scope: "subtree", cursor: "page-two" },
  ]);
  await within(peek).findByRole("status", { name: "Loading" });
  fireEvent.scroll(peek);
  expect(screen.getByTestId("activity-peek")).toBe(peek);
  await act(async () => ActivityBoundaryObserver.intersect());
  await within(peek).findByRole("button", { name: /Direct page row 20/ });
  expect(within(peek).getAllByRole("button", { name: /Direct page row/ })).toHaveLength(21);
  expect(reads()).toEqual([
    { ref: "grandchild", scope: "subtree" },
    { ref: "grandchild", scope: "subtree", cursor: "page-two" },
    { ref: "grandchild", scope: "subtree", cursor: "page-three" },
  ]);
  expect(leaf()).toBe("grandchild");
});

test("selecting a folded parent retargets Tasks without losing the open child", async () => {
  const { client, mount } = fixture();
  client.on("evener/tasks/list", ({ ref }) => ({
    data:
      ref === "child"
        ? [{ id: 1, type: "implement", description: "Readable parent task", prompt: "", status: "open" }]
        : [],
  }));
  activitySidebarStore.getState().openWith("tasks");
  mount();
  await conversationMounted("grandchild");
  fireEvent.click(scope("child").getByRole("button", { name: /^Show / }));
  await conversationMounted("child");
  const sidebar = await screen.findByTestId("activity-sidebar");
  expect(await within(sidebar).findByText("Readable parent task")).toBeTruthy();
  expect(leaf()).toBe("grandchild");
  fireEvent.click(scope("grandchild").getByRole("button", { name: /^Show / }));
  await conversationMounted("grandchild");
  await waitFor(() => expect(within(sidebar).queryByText("Readable parent task")).toBeNull());
});
test("Escape closes the keyboard-opened mobile peek before the sidebar", async ({ onTestFinished }) => {
  onTestFinished(installMobileCascadeViewport());
  const user = userEvent.setup();
  const { mount } = fixture();
  activitySidebarStore.getState().openWith("agents");
  mount();
  await conversationMounted("grandchild");
  const trigger = scope("grandchild").getByRole("button", { name: /^Agents,/ });
  trigger.focus();
  expect(document.activeElement).toBe(trigger);
  await user.keyboard("{Enter}");
  const peek = await screen.findByTestId("activity-peek");
  await waitFor(() => expect(peek.contains(document.activeElement)).toBe(true));
  await user.keyboard("{Escape}");
  await waitFor(() => expect(screen.queryByTestId("activity-peek")).toBeNull());
  expect(activitySidebarStore.getState().open).toBe(true);
  expect(leaf()).toBe("grandchild");
  expect(document.activeElement).toBe(trigger);
  await user.keyboard("{Escape}");
  expect(activitySidebarStore.getState().open).toBe(false);
  expect(leaf()).toBe("grandchild");
});

// A cascade scope's Agents chip counts that scope's subagents at every depth,
// as the footer does: here each scope runs one child of its own and three in
// all, finished one of four.
test("a cascade scope's Agents chip counts its subagents at every depth", async ({ onTestFinished }) => {
  onTestFinished(installMobileCascadeViewport());
  const { client, mount } = fixture();
  client.on("evener/thread/activity/read", ({ ref, scope }) => ({
    ...activitySummary(ref, scope),
    context: cascadeContext(
      ref,
      ref === "grandchild" || ref === "sibling" ? ["root", "child"] : ref === "root" ? [] : ["root"],
    ),
    delegates:
      scope === "subtree"
        ? { known: true, total: 4, active: 3, failed: 0, completed: 1 }
        : { known: true, total: 1, active: 1, failed: 0, completed: 0 },
  }));
  mount();
  expect(
    await scope("grandchild").findByRole("button", { name: "Agents, 3 of 4 active - peek at grandchild" }),
  ).toBeTruthy();
});

test("desktop never exposes ancestor content or controls above a hidden origin", async () => {
  const { client } = fixture();
  const origin = { id: "origin", type: "session" as const, slot: "main" as const, params: { ref: "child" } };
  const cascadeParams: SessionZoomParams = {
    ref: "child",
    source: { type: "session" as const, params: { ref: "child" } },
    edges: [],
    inspection: { origin: { paneId: "origin", type: "session" as const, ref: "child" } },
  };
  const cascade = {
    id: "cascade",
    type: "sessionZoom" as const,
    slot: "secondary" as const,
    params: cascadeParams,
  };
  workspaceStore.setState({ panes: [origin, cascade], focusedPaneId: "cascade" });
  const { recordCascadeOrigin } = await import("./inspectionOrigin");
  recordCascadeOrigin(cascade, origin);
  client.on("evener/thread/activity/read", ({ ref, scope }) => ({
    ...activitySummary(ref, scope),
    context: cascadeContext(ref, ref === "child" ? ["root"] : []),
  }));
  await act(async () => {
    render(
      <ClientProvider client={client}>
        <MotionProvider>
          <Zoom paneId="cascade" params={cascadeParams} focused />
          <ActivitySidebar mobile={transcriptDisplayStore.getState().viewport === "mobile"} />
        </MotionProvider>
      </ClientProvider>,
    );
  });
  expect(screen.queryByTestId("cascade-column")).toBeNull();
  expect(screen.queryByTestId("cascade-spine")).toBeNull();
  expect(screen.queryByTestId("cascade-activity-controls")).toBeNull();
  expect(screen.queryByText("root real content")).toBeNull();
});

test("mobile sibling controls can load the rest of the delegate collection", async ({ onTestFinished }) => {
  onTestFinished(installMobileCascadeViewport());
  const f = fixture();
  f.client.on("evener/thread/delegates/list", ({ ref, scope, cursor }) => {
    const page = f.delegatesPage(ref, scope);
    if (ref !== "child") return page;
    return {
      ...page,
      delegates: cursor
        ? [activityDelegate({ ownerRef: ref, childRef: "grandchild", delegateId: "edge-grandchild" })]
        : page.delegates,
      page: { complete: !!cursor, issues: [], ...(!cursor ? { nextCursor: "older" } : {}) },
    };
  });
  f.mount();
  await conversationMounted("grandchild");
  const controls = scope("grandchild");
  await userEvent.setup().click(await controls.findByRole("button", { name: "Load more siblings" }));
  expect(await controls.findByRole("button", { name: /Next sibling/ })).toBeTruthy();
  expect(controls.queryByRole("button", { name: "Load more siblings" })).toBeNull();
});

test("sibling navigation leaves configured brackets to the dispatcher", async () => {
  const f = fixture();
  f.client.on("evener/thread/delegates/list", ({ ref, scope }) => {
    const page = f.delegatesPage(ref, scope);
    return {
      ...page,
      delegates: [
        activityDelegate({ ownerRef: ref, childRef: "grandchild", delegateId: "edge-grandchild" }),
        ...page.delegates,
      ],
    };
  });
  f.mount();
  await conversationMounted("grandchild");
  const button = cascadeScope("grandchild");
  expect(scope("grandchild").queryByRole("navigation", { name: "Sibling agents" })).toBeNull();
  const event = { key: "]", code: "BracketRight" };
  const saved = prefsStore.getState().characterKeyTriggers;
  try {
    act(() => prefsStore.setState({ characterKeyTriggers: false }));
    fireEvent.keyDown(button, event);
    expect(leaf()).toBe("grandchild");
  } finally {
    act(() => prefsStore.setState({ characterKeyTriggers: saved }));
  }
  const registry = keybindingsRegistry.getState();
  registry.registerBinding({ id: "custom-sibling", actionId: "jump", chord: "BracketRight" });
  try {
    fireEvent.keyDown(button, event);
    expect(leaf()).toBe("grandchild");
  } finally {
    registry.unregisterBinding("custom-sibling");
  }
  await act(async () => {
    fireEvent.keyDown(button, event);
  });
  expect(leaf()).toBe("sibling");
});

test("keyboard sibling navigation focuses the reading surface in the pane document", async ({ onTestFinished }) => {
  const f = fixture();
  f.client.on("evener/thread/delegates/list", ({ ref, scope }) => {
    const page = f.delegatesPage(ref, scope);
    return {
      ...page,
      delegates: [
        activityDelegate({ ownerRef: ref, childRef: "grandchild", delegateId: "edge-grandchild" }),
        ...page.delegates,
      ],
    };
  });
  const frame = document.createElement("iframe");
  document.body.append(frame);
  const doc = frame.contentDocument!;
  const host = doc.createElement("div");
  doc.body.append(host);
  chromeStore.getState().setPaneDocumentFor("cascade", doc);
  const view = render(f.contents(), { container: host });
  onTestFinished(() => {
    view.unmount();
    chromeStore.getState().setPaneDocumentFor("cascade", null);
    frame.remove();
  });
  await within(host).findByRole("textbox", { name: /^message$/i });
  const button = within(host).getByTestId("cascade-column");
  const user = userEvent.setup({ document: doc });
  button.focus();
  await user.keyboard("]");
  expect(leaf()).toBe("sibling");
  await waitFor(() => expect(doc.activeElement?.getAttribute("data-scope-ref")).toBe("sibling"));
});

test("an in-place cascade can display its selected source without losing descendants", async () => {
  fixture().mount();
  await conversationMounted("grandchild");
  await act(async () => selectAgentColumn("cascade", "root"));
  await conversationMounted("root");
  expect(cascadeScope("root", "cascade-column")).toBeTruthy();
  expect(leaf()).toBe("grandchild");
});
