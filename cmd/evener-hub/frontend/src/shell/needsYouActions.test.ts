import { deferred } from "@evener/appwire-client/testing/deferred";
// @vitest-environment jsdom

import type { NavigationSessionSummary, ThreadModel } from "@evener/appwire-client";
import { keyID, type ResourceState } from "@evener/appwire-client/state/navigation";
import { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { capability, manifest, wireSnapshot } from "@evener/appwire-client/testing/navigation";
import { afterEach, expect, test, vi } from "vitest";
import { connectionStore } from "../stores/connection";
import { navigationStore, resetNavigationStoreForTests } from "../stores/navigation/store";
import { threadsStore } from "../stores/threads";
import "../panes/doc";
import "../panes/session";
import "../panes/transcript";
import "../panes/zoom";
import { enterAgentCascade, popAgentCascade, reconcileCascadeBinding } from "../panes/zoom/actions";
import { prefsStore } from "../stores/prefs";
import { activityDelegate } from "../stores/sessionActivityTestUtils";
import { chromeStore, resetChromeStoreForTests } from "./chromeStore";
import { focusedSessionRef } from "./focusedSession";
import { createNeedsYouController, type NeedsYouController } from "./needsYouActions";
import { installNeedsYouPage, needsYouRow, updateNeedsYouPage } from "./needsYouTestUtils";
import { closePalette, openPalette, paletteStore } from "./palette/paletteController";
import { conversationPaneLifetime } from "./paneLifetime";
import * as routing from "./routing";
import { navigate } from "./routing";
import { resetWorkspaceStoreForTests, workspaceStore } from "./workspace";

function whenNavigation(predicate: (state: ReturnType<typeof navigationStore.getState>) => boolean): Promise<void> {
  if (predicate(navigationStore.getState())) return Promise.resolve();
  return new Promise((resolve) => {
    const unsubscribe = navigationStore.subscribe((state) => {
      if (!predicate(state)) return;
      unsubscribe();
      resolve();
    });
  });
}

async function whenSectionSettled(): Promise<void> {
  await whenNavigation(
    (state) =>
      !!state.manifest?.data &&
      [...state.resources.values()].some(
        (resource) => resource.key.kind === "section" && !resource.loading && !!resource.data,
      ),
  );
}

async function whenSectionFailed(): Promise<void> {
  await whenNavigation((state) =>
    [...state.resources.values()].some(
      (resource) =>
        resource.key.kind === "section" &&
        !resource.loading &&
        resource.error !== null &&
        state.visibleResourceKeys.has(keyID(resource.key)),
    ),
  );
  // The revalidator clears its in-flight promise after emitting the failure.
  await Promise.resolve();
}

const seedSectionPage = (offset: number, refs: string[], patch: Partial<ResourceState<unknown>> = {}) =>
  installNeedsYouPage(
    offset,
    refs.map((ref) => needsYouRow(ref)),
    patch,
  );

type NeedsYouPageSpec = {
  sessions?: Array<string | NavigationSessionSummary>;
  remaining?: number;
  revision?: number;
  error?: Error;
};

type NeedsYouClientOptions = {
  generationId: string;
  count: number;
};

function needsYouClient(
  pages: Record<number, NeedsYouPageSpec> | ((offset: number) => NeedsYouPageSpec),
  { generationId, count }: NeedsYouClientOptions,
) {
  const client = new FakeClient("ready");
  const requests: Array<{ resource: string; offset?: number; limit?: number }> = [];
  const reads: Array<{ offset?: number; limit?: number }> = [];
  const offsets: number[] = [];
  client.on("evener/navigation/read", (params) => {
    requests.push({ resource: params.resource, offset: params.offset, limit: params.limit });
    if (params.resource === "manifest") {
      return wireSnapshot(
        params,
        manifest({
          generation_id: generationId,
          sections: { live: { count: 0 }, needs_you: { count }, pin_sections: { count: 0 } },
        }),
        '"manifest"',
        1,
        generationId,
      );
    }
    if (params.resource !== "section" || params.section !== "needs_you") {
      throw new Error(`Unexpected navigation resource ${params.resource}`);
    }
    const offset = params.offset ?? -1;
    offsets.push(offset);
    reads.push({ offset: params.offset, limit: params.limit });
    const page = typeof pages === "function" ? pages(offset) : pages[offset];
    if (!page) throw new Error(`Unexpected needs-you offset ${offset}`);
    if (page.error) throw page.error;
    return wireSnapshot(
      params,
      {
        sessions: (page.sessions ?? []).map((session) => (typeof session === "string" ? { ref: session } : session)),
        remaining: page.remaining ?? 0,
      },
      `"page-${page.revision ?? 1}"`,
      page.revision ?? 1,
      generationId,
    );
  });
  return { client, reads, offsets, requests };
}

async function heldNeedsYouPage(ref = "local:b", generationId = "generation_test") {
  const client = new FakeClient("ready");
  const entered = deferred<void>();
  const response = deferred<void>();
  const offsets: number[] = [];
  const limits: Array<number | undefined> = [];
  const reads: Array<{ offset?: number; limit?: number }> = [];
  client.on("evener/navigation/read", async (params) => {
    if (params.resource === "manifest") {
      return wireSnapshot(
        params,
        manifest({
          generation_id: generationId,
          sections: { live: { count: 0 }, needs_you: { count: 1 }, pin_sections: { count: 0 } },
        }),
        '"one"',
        1,
        generationId,
      );
    }
    if (params.resource !== "section" || params.section !== "needs_you") {
      throw new Error(`Unexpected navigation resource ${params.resource}`);
    }
    offsets.push(params.offset ?? -1);
    limits.push(params.limit);
    reads.push({ offset: params.offset, limit: params.limit });
    entered.resolve();
    await response.promise;
    return wireSnapshot(params, { sessions: [{ ref }], remaining: 0 }, '"one"', 1, generationId);
  });
  navigationStore.init(client, capability(generationId));
  await entered.promise;
  return { release: () => response.resolve(), offsets, limits, reads };
}

function pane(id: string) {
  const record = workspaceStore.getState().panes.find((item) => item.id === id);
  if (!record) throw new Error(`Missing pane ${id}`);
  return record;
}

function routePosition() {
  return { path: window.location.pathname, historyLength: window.history.length, state: window.history.state };
}

function whenBlocked(controller: NeedsYouController, blocked: boolean): Promise<void> {
  if (controller.getSnapshot().blocked === blocked) return Promise.resolve();
  return new Promise((resolve) => {
    const unsubscribe = controller.subscribe(() => {
      if (controller.getSnapshot().blocked !== blocked) return;
      unsubscribe();
      resolve();
    });
  });
}

afterEach(() => {
  closePalette();
  resetNavigationStoreForTests();
  resetWorkspaceStoreForTests();
  resetChromeStoreForTests();
  window.history.replaceState({}, "", "/");
});

test("More requests one bounded real needs-you page and keeps its snapshot stable", async () => {
  const { client, requests: reads } = needsYouClient(
    {
      0: { sessions: ["local:first"], remaining: 1 },
      1: { sessions: ["local:second"], remaining: 0 },
    },
    { generationId: "actions-test", count: 2 },
  );
  const release = navigationStore.init(client, capability("actions-test"));
  await whenSectionSettled();
  const controller = createNeedsYouController();
  const before = controller.getSnapshot();
  expect(controller.getSnapshot()).toBe(before);
  await controller.loadMore();
  expect(reads.filter((read) => read.resource === "section").map(({ offset, limit }) => [offset, limit])).toEqual([
    [0, 50],
    [1, 50],
  ]);
  expect(controller.getSnapshot().canLoadMore).toBe(false);
  controller.dispose();
  release();
});

test("dispose releases the action owner's subscriptions", () => {
  const controller = createNeedsYouController();
  const before = controller.getSnapshot();
  let calls = 0;
  controller.subscribe(() => calls++);
  controller.dispose();
  navigationStore.setState({ clientGenerationID: "after-dispose" });
  expect(controller.getSnapshot()).toBe(before);
  expect(calls).toBe(0);
});

test("a deliberate retry recovers a failed boundary page", async () => {
  let calls = 0;
  const { client, offsets } = needsYouClient(
    () => (++calls === 1 ? { error: new Error("transport failure") } : { sessions: ["local:recovered"], remaining: 0 }),
    { generationId: "retry-generation", count: 1 },
  );
  navigationStore.init(client, capability("retry-generation"));
  await whenSectionFailed();
  const controller = createNeedsYouController();
  // The failed first page leaves no session to offer, so the control has
  // nothing to show, while the controller still owes the reader a retry.
  expect(controller.getSnapshot().choices).toEqual([]);
  expect(controller.getSnapshot().canLoadMore).toBe(true);
  await controller.loadMore();
  expect(offsets).toEqual([0, 0]);
  expect(controller.getSnapshot().choices.map((choice) => choice.summary.ref)).toEqual(["local:recovered"]);
  controller.dispose();
});

test("next retries a failed boundary page and opens its recovered row", async () => {
  let calls = 0;
  const { client, reads } = needsYouClient(
    () => (++calls === 1 ? { error: new Error("transport failure") } : { sessions: ["local:recovered"], remaining: 0 }),
    { generationId: "next-retry-generation", count: 1 },
  );
  navigationStore.init(client, capability("next-retry-generation"));
  await whenSectionFailed();
  const controller = createNeedsYouController();
  expect(reads).toEqual([{ offset: 0, limit: 50 }]);
  expect(
    [...navigationStore.getState().resources.values()].some(
      (resource) =>
        resource.key.kind === "section" &&
        resource.key.section === "needs_you" &&
        !resource.loading &&
        resource.error !== null,
    ),
  ).toBe(true);
  // Failure is contained: the shell stays put with no session opened.
  expect(window.location.pathname).toBe("/");
  expect(workspaceStore.getState().mainPane()?.type).not.toBe("session");

  await controller.next();

  expect(
    [...navigationStore.getState().resources.values()].some(
      (resource) =>
        resource.key.kind === "section" &&
        resource.key.section === "needs_you" &&
        !resource.loading &&
        resource.error === null &&
        resource.data !== null,
    ),
  ).toBe(true);
  expect(workspaceStore.getState().mainPane()?.params).toMatchObject({ ref: "local:recovered" });
  expect(reads).toEqual([
    { offset: 0, limit: 50 },
    { offset: 0, limit: 50 },
  ]);
  expect(window.location.pathname).toBe("/s/local%3Arecovered");
  expect(focusedSessionRef()).toBe("local:recovered");
  controller.dispose();
});

test("demand retries a failed later page at its own offset before advancing", async () => {
  const { client, offsets } = needsYouClient(
    (offset) =>
      offset === 0
        ? {
            sessions: Array.from({ length: 50 }, (_, index) => `local:first-${index}`),
            remaining: 2,
          }
        : { sessions: ["local:later-a", "local:later-b"], remaining: 0 },
    { generationId: "retry-later-generation", count: 52 },
  );
  navigationStore.init(client, capability("retry-later-generation"));
  await whenSectionSettled();
  const controller = createNeedsYouController();
  // Page zero arrives with the boot manifest; one More loads the second page.
  await controller.loadMore();
  expect(offsets).toEqual([0, 50]);

  // A refresh of the loaded later page fails: the revalidator keeps the rows
  // it already has and marks the page stale with the error, so the page's
  // choices are unusable until that exact page is read again.
  const pageKey = { kind: "section", section: "needs_you", offset: 50, limit: 50 } as const;
  const resources = new Map(navigationStore.getState().resources);
  resources.set(keyID(pageKey), {
    key: pageKey,
    data: {
      generation_id: "retry-later-generation",
      revision: 1,
      sessions: [
        {
          ref: "local:later-a",
          host_id: "local",
          session_id: "local:later-a",
          title: "local:later-a",
          project: "Proj",
          state: "awaiting",
          kind: "session",
          live: true,
          children: [],
        },
      ],
      remaining: 0,
      truncated: false,
    },
    loadedRevision: 1,
    targetRevision: 1,
    forceToken: 0,
    etag: '"page"',
    loading: false,
    stale: true,
    error: new Error("transport failure"),
    generationID: "retry-later-generation",
  });
  const visibleResourceKeys = new Set(navigationStore.getState().visibleResourceKeys);
  visibleResourceKeys.add(keyID(pageKey));
  navigationStore.setState({ resources, visibleResourceKeys });

  await controller.loadMore();
  // The retry asks for the failed page itself, not the offset past it.
  expect(offsets.at(-1)).toBe(50);
  controller.dispose();
});

test("next and select navigate the exact server-ordered reader while More leaves history and focus unchanged", async () => {
  const { client, offsets: pageReads } = needsYouClient(
    { 0: { sessions: ["local:a", "local:b", "local:c"], remaining: 0 } },
    { generationId: "outcome-generation", count: 3 },
  );
  navigationStore.init(client, capability("outcome-generation"));
  await whenSectionSettled();

  window.history.replaceState({}, "", "/s/local%3Aa");
  const sourceId = workspaceStore.getState().openPane("session", { ref: "local:a" });
  const controller = createNeedsYouController();
  openPalette();
  expect(controller.getSnapshot().blocked).toBe(true);
  await controller.next();
  expect(window.location.pathname).toBe("/s/local%3Aa");
  closePalette();
  expect(controller.getSnapshot().blocked).toBe(false);
  const editor = document.createElement("textarea");
  document.body.append(editor);
  editor.focus();
  const beforeNext = window.history.length;
  const previous = connectionStore.getState().client;
  connectionStore.setState({ client });
  try {
    await controller.next();
    expect(pageReads).toEqual([0]);
  } finally {
    connectionStore.setState({ client: previous });
  }
  expect(window.location.pathname).toBe("/s/local%3Ab");
  const b = workspaceStore
    .getState()
    .panes.find((pane) => (pane.params as { ref?: string } | undefined)?.ref === "local:b");
  expect(b).toBeDefined();
  expect(workspaceStore.getState().focusedPaneId).toBe(b?.id);
  expect(workspaceStore.getState().focusedPaneId).not.toBe(sourceId);
  expect(window.history.length).toBe(beforeNext + 1);
  expect(controller.getSnapshot().nextRef).toBe("local:c");
  editor.remove();

  controller.select("local:a");
  expect(window.location.pathname).toBe("/s/local%3Aa");
  const a = workspaceStore
    .getState()
    .panes.find((pane) => (pane.params as { ref?: string } | undefined)?.ref === "local:a");
  expect(workspaceStore.getState().focusedPaneId).toBe(a?.id);
  expect(window.history.length).toBe(beforeNext + 2);

  const beforeMore = {
    pathname: window.location.pathname,
    focusedPaneId: workspaceStore.getState().focusedPaneId,
    historyLength: window.history.length,
  };
  await controller.loadMore();
  // The settled page reports nothing remaining and the manifest count matches
  // its rows: the queue is complete, so More spends no read (#4912).
  expect(pageReads).toEqual([0]);
  expect({
    pathname: window.location.pathname,
    focusedPaneId: workspaceStore.getState().focusedPaneId,
    historyLength: window.history.length,
  }).toEqual(beforeMore);
  controller.dispose();
});

test("Next advances when the new page sorts before the reader with more pages remaining", async () => {
  const row = (name: string, day: number) => ({
    ...needsYouRow(`local:${name}`),
    updated_at: `2026-05-0${day}T00:00:00Z`,
  });
  const { client, offsets } = needsYouClient(
    {
      0: { sessions: [row("a", 1)], remaining: 3 },
      1: { sessions: [row("b", 2), row("c", 3)], remaining: 1 },
    },
    { generationId: "recent-wrap", count: 4 },
  );
  navigationStore.init(client, capability("recent-wrap"));
  await whenSectionSettled();
  window.history.replaceState({}, "", "/s/local%3Aa");
  workspaceStore.getState().openPane("session", { ref: "local:a" });
  const oldOrder = prefsStore.getState().liveSessionOrder;
  prefsStore.setState({ liveSessionOrder: "lastActivity" });
  const controller = createNeedsYouController();
  try {
    await controller.next();
    expect(offsets).toEqual([0, 1]);
    expect(window.location.pathname).toBe("/s/local%3Ac");
    expect(controller.getSnapshot().choices.map((choice) => choice.summary.ref)).toEqual([
      "local:c",
      "local:b",
      "local:a",
    ]);
  } finally {
    controller.dispose();
    prefsStore.setState({ liveSessionOrder: oldOrder });
  }
});

test("Next leads with a live Project Manager under both preferences while past Managers keep ordinary order", async () => {
  const rows = [
    {
      ...needsYouRow("local:pm"),
      manager: true,
      project_manager: true,
      created_at: "2026-05-01T00:00:00Z",
      updated_at: "2026-05-01T00:00:00Z",
    },
    {
      ...needsYouRow("local:past-pm"),
      manager: true,
      project_manager: true,
      live: false,
      created_at: "2026-05-04T00:00:00Z",
      updated_at: "2026-04-01T00:00:00Z",
    },
    {
      ...needsYouRow("local:worker"),
      created_at: "2026-05-03T00:00:00Z",
      updated_at: "2026-05-03T00:00:00Z",
    },
  ];
  const { client } = needsYouClient(
    { 0: { sessions: rows, remaining: 0 } },
    { generationId: "manager-next", count: 3 },
  );
  navigationStore.init(client, capability("manager-next"));
  await whenSectionSettled();
  const oldOrder = prefsStore.getState().liveSessionOrder;
  const controller = createNeedsYouController();
  try {
    for (const [order, expected] of [
      ["createdAt", ["local:pm", "local:past-pm", "local:worker"]],
      ["lastActivity", ["local:pm", "local:worker", "local:past-pm"]],
    ] as const) {
      prefsStore.setState({ liveSessionOrder: order });
      expect(controller.getSnapshot().choices.map((choice) => choice.summary.ref)).toEqual(expected);
      expect(controller.getSnapshot().nextRef).toBe("local:pm");
    }
    await controller.next();
    expect(window.location.pathname).toBe("/s/local%3Apm");
    expect(workspaceStore.getState().mainPane()?.params).toMatchObject({ ref: "local:pm" });
    expect(controller.getSnapshot().nextRef).toBe("local:worker");
  } finally {
    controller.dispose();
    prefsStore.setState({ liveSessionOrder: oldOrder });
  }
});

test("an incomplete last-loaded row demands one page before any wrap", async () => {
  const { client, offsets } = needsYouClient(
    (offset) =>
      offset === 0 ? { sessions: ["local:a", "local:b"], remaining: 1 } : { sessions: ["local:c"], remaining: 0 },
    { generationId: "partial-wrap", count: 3 },
  );
  navigationStore.init(client, capability("partial-wrap"));
  await whenSectionSettled();
  window.history.replaceState({}, "", "/s/local%3Ab");
  const sourceId = workspaceStore.getState().openPane("session", { ref: "local:b" });
  const controller = createNeedsYouController();

  expect(controller.getSnapshot().choices.map((choice) => choice.summary.ref)).toEqual(["local:a", "local:b"]);
  expect(controller.getSnapshot().nextRef).toBeNull();
  const before = window.history.length;
  await controller.next();
  expect(offsets).toEqual([0, 2]);
  expect(window.location.pathname).toBe("/s/local%3Ac");
  const c = workspaceStore
    .getState()
    .panes.find((pane) => (pane.params as { ref?: string } | undefined)?.ref === "local:c");
  expect(c).toBeDefined();
  expect(workspaceStore.getState().focusedPaneId).toBe(c?.id);
  expect(workspaceStore.getState().focusedPaneId).not.toBe(sourceId);
  expect(window.history.length).toBe(before + 1);
  controller.dispose();
});

test("self-only incomplete pages leave one deliberate demand available without recursive filling", async () => {
  const { client, offsets } = needsYouClient(
    (offset) => (offset === 2 ? { sessions: ["local:b"], remaining: 0 } : { sessions: ["local:a"], remaining: 1 }),
    { generationId: "self-incomplete", count: 3 },
  );
  navigationStore.init(client, capability("self-incomplete"));
  await whenSectionSettled();
  window.history.replaceState({}, "", "/s/local%3Aa");
  workspaceStore.getState().openPane("session", { ref: "local:a" });
  const controller = createNeedsYouController();

  await controller.next();
  expect(offsets).toEqual([0, 1]);
  expect(controller.getSnapshot().nextRef).toBeNull();
  expect(controller.getSnapshot().canLoadMore).toBe(true);
  expect(window.location.pathname).toBe("/s/local%3Aa");
  await controller.next();
  expect(offsets).toEqual([0, 1, 2]);
  expect(window.location.pathname).toBe("/s/local%3Ab");
  controller.dispose();
});

test("a failed later page keeps healthy choices selectable and retries the same boundary", async () => {
  let boundaryCalls = 0;
  const { client, offsets } = needsYouClient(
    (offset) => {
      if (offset === 2 && boundaryCalls++ === 0) return { error: new Error("boundary failed") };
      return offset === 0
        ? { sessions: ["local:a", "local:b"], remaining: 1 }
        : { sessions: ["local:c"], remaining: 0 };
    },
    { generationId: "healthy-retry", count: 3 },
  );
  navigationStore.init(client, capability("healthy-retry"));
  await whenSectionSettled();
  window.history.replaceState({}, "", "/s/local%3Aa");
  workspaceStore.getState().openPane("session", { ref: "local:a" });
  const controller = createNeedsYouController();
  const generation = navigationStore.getState().clientGenerationID;
  await controller.loadMore();
  expect(offsets).toEqual([0, 2]);
  // The failed later page keeps the queue it already had, so the control
  // still has sessions to offer while the retry is owed.
  expect(controller.getSnapshot().canLoadMore).toBe(true);
  expect(controller.getSnapshot().choices.find((choice) => choice.summary.ref === "local:b")?.selectable).toBe(true);

  const before = window.history.length;
  controller.select("local:b");
  expect(window.location.pathname).toBe("/s/local%3Ab");
  const b = workspaceStore
    .getState()
    .panes.find((pane) => (pane.params as { ref?: string } | undefined)?.ref === "local:b");
  expect(workspaceStore.getState().focusedPaneId).toBe(b?.id);
  expect(window.history.length).toBe(before + 1);

  await controller.loadMore();
  expect(offsets).toEqual([0, 2, 2]);
  expect(navigationStore.getState().clientGenerationID).toBe(generation);
  expect(controller.getSnapshot().choices.map((choice) => choice.summary.ref)).toEqual([
    "local:a",
    "local:b",
    "local:c",
  ]);
  controller.dispose();
});

test("a stale resource blocks selection until its actual refreshed response restores it", async () => {
  const client = new FakeClient("ready");
  let refreshPage!: () => void;
  let refreshEntered!: () => void;
  const refreshStarted = new Promise<void>((resolve) => (refreshEntered = resolve));
  let refreshed = false;
  let calls = 0;
  client.on("evener/navigation/read", (params) => {
    if (params.resource === "manifest") {
      return wireSnapshot(
        params,
        manifest({
          generation_id: "stale-refresh",
          sections: { live: { count: 0 }, needs_you: { count: 2 }, pin_sections: { count: 0 } },
        }),
        '"manifest"',
        1,
        "stale-refresh",
      );
    }
    if (params.resource === "section") {
      calls++;
      if (calls === 1) {
        return wireSnapshot(
          params,
          { sessions: [{ ref: "local:a" }, { ref: "local:b" }], remaining: 0 },
          '"stale-1"',
          1,
          "stale-refresh",
        );
      }
      refreshEntered();
      return new Promise((resolve) => {
        refreshPage = () => {
          refreshed = true;
          resolve(
            wireSnapshot(
              params,
              { sessions: [{ ref: "local:a" }, { ref: "local:b" }], remaining: 0 },
              '"stale-2"',
              2,
              "stale-refresh",
            ),
          );
        };
      });
    }
    throw new Error(`unexpected resource ${params.resource}`);
  });
  navigationStore.init(client, capability("stale-refresh"));
  await whenSectionSettled();
  window.history.replaceState({}, "", "/s/local%3Aa");
  workspaceStore.getState().openPane("session", { ref: "local:a" });
  const controller = createNeedsYouController();
  const key = [...navigationStore.getState().resources.keys()][0];
  const initialURL = window.location.pathname;
  client.emitNotification({
    method: "evener/navigation/invalidated",
    params: {
      generationId: "stale-refresh",
      sequence: 1,
      targets: [{ kind: "section", section: "needs_you", revision: 2 }],
    },
  } as never);
  await whenNavigation((state) =>
    [...state.resources.values()].some(
      (resource) => resource.key.kind === "section" && resource.loading && resource.stale,
    ),
  );
  await refreshStarted;
  expect(key).toBeDefined();
  expect(controller.getSnapshot().choices.find((choice) => choice.summary.ref === "local:b")?.selectable).toBe(false);
  expect(controller.getSnapshot().choices.find((choice) => choice.summary.ref === "local:b")?.refreshState).toBe(
    "refreshing",
  );
  controller.select("local:b");
  expect(window.location.pathname).toBe(initialURL);
  expect(
    workspaceStore.getState().panes.some((pane) => (pane.params as { ref?: string } | undefined)?.ref === "local:b"),
  ).toBe(false);

  refreshPage();
  await whenNavigation(
    (state) =>
      refreshed &&
      [...state.resources.values()].some(
        (resource) => resource.key.kind === "section" && !resource.stale && !resource.loading,
      ),
  );
  expect(controller.getSnapshot().choices.find((choice) => choice.summary.ref === "local:b")?.selectable).toBe(true);
  expect(controller.getSnapshot().choices.find((choice) => choice.summary.ref === "local:b")?.refreshState).toBeNull();
  const before = window.history.length;
  controller.select("local:b");
  expect(window.location.pathname).toBe("/s/local%3Ab");
  const b = workspaceStore
    .getState()
    .panes.find((pane) => (pane.params as { ref?: string } | undefined)?.ref === "local:b");
  expect(workspaceStore.getState().focusedPaneId).toBe(b?.id);
  expect(window.history.length).toBe(before + 1);
  controller.dispose();
});

test.each([
  { read: "refresh", returned: "local:c", expected: "local:a" },
  { read: "retry", returned: "local:c", expected: "local:a" },
  { read: "refresh", returned: "local:b", expected: "local:b" },
  { read: "retry", returned: "local:b", expected: "local:b" },
])("a press on local:b keeps its target when a $read returns $returned", async ({ read, returned, expected }) => {
  const generationId = "pressed-target";
  let firstPageReads = 0;
  const { client } = needsYouClient(
    (offset) => {
      if (offset !== 0) return { sessions: [] };
      if (++firstPageReads === 1) return { sessions: ["local:b"] };
      if (read === "retry" && firstPageReads === 2) return { error: new Error("refresh failed") };
      return { sessions: [returned], revision: 2 };
    },
    { generationId, count: 1 },
  );
  navigationStore.init(client, capability(generationId));
  await whenSectionSettled();
  window.history.replaceState({}, "", "/s/local%3Aa");
  workspaceStore.getState().openPane("session", { ref: "local:a" });
  const controller = createNeedsYouController();
  client.emitNotification({
    method: "evener/navigation/invalidated",
    params: { generationId, sequence: 1, targets: [{ kind: "section", section: "needs_you", revision: 2 }] },
  } as never);
  if (read === "retry") {
    await whenSectionFailed();
  } else {
    await whenNavigation((state) =>
      [...state.resources.values()].some((page) => page.key.kind === "section" && page.stale && page.loading),
    );
  }
  expect(controller.getSnapshot().choices[0]).toMatchObject({ summary: { ref: "local:b" }, selectable: false });

  await controller.next("local:b");

  expect(controller.getSnapshot().choices[0]).toMatchObject({ summary: { ref: returned }, selectable: true });
  expect(focusedSessionRef()).toBe(expected);
  expect(window.location.pathname).toBe(`/s/${encodeURIComponent(expected)}`);
  controller.dispose();
});

test("a refresh-state change alone reaches the controller's subscribers", () => {
  seedSectionPage(0, ["local:a"]);
  seedSectionPage(50, ["local:failed"], { stale: true, error: new Error("held failure") });
  seedSectionPage(100, ["local:loading"], { stale: true, loading: true });
  seedSectionPage(150, ["local:flip"], { stale: true, loading: true });
  const controller = createNeedsYouController();
  let calls = 0;
  controller.subscribe(() => calls++);

  updateNeedsYouPage(150, { stale: true, loading: false, error: new Error("refresh failed") });

  expect(calls).toBe(1);
  expect(controller.getSnapshot().choices.find((choice) => choice.summary.ref === "local:flip")?.refreshState).toBe(
    "failed",
  );
  controller.dispose();
});

test("duplicate next activations share one held page read and make at most one history hop", async () => {
  const {
    release: releasePage,
    offsets: pageOffsets,
    limits: pageLimits,
  } = await heldNeedsYouPage("local:b", "held-next");
  window.history.replaceState({}, "", "/s/local%3Aa");
  workspaceStore.getState().openPane("session", { ref: "local:a" });
  const controller = createNeedsYouController();
  const before = window.history.length;
  const first = controller.next();
  const second = controller.next();
  releasePage();
  await Promise.all([first, second]);
  expect(pageOffsets).toEqual([0]);
  expect(pageLimits).toEqual([50]);
  expect(
    [...navigationStore.getState().resources.values()]
      .filter((resource) => resource.key.kind === "section" && resource.key.section === "needs_you")
      .every((resource) => !resource.loading && resource.error === null && resource.data !== null),
  ).toBe(true);
  expect(window.location.pathname).toBe("/s/local%3Ab");
  const b = workspaceStore
    .getState()
    .panes.find((pane) => (pane.params as { ref?: string } | undefined)?.ref === "local:b");
  expect(workspaceStore.getState().focusedPaneId).toBe(b?.id);
  expect(focusedSessionRef()).toBe("local:b");
  expect(window.history.length).toBe(before + 1);
  controller.dispose();
});

test("complete empty and self-only resources hide unavailable navigation without extra reads", async () => {
  const { client, offsets } = needsYouClient(
    { 0: { sessions: [], remaining: 0 } },
    { generationId: "complete-empty", count: 0 },
  );
  navigationStore.init(client, capability("complete-empty"));
  const controller = createNeedsYouController();
  expect(controller.getSnapshot().canLoadMore).toBe(true);
  await controller.loadMore();
  expect(offsets).toEqual([0]);
  expect(controller.getSnapshot().choices).toEqual([]);
  expect(controller.getSnapshot().nextRef).toBeNull();
  expect(controller.getSnapshot().canLoadMore).toBe(false);
  controller.dispose();
});

test("next on a complete empty page navigates nowhere and spends no page read", async () => {
  const { client, reads } = needsYouClient(
    { 0: { sessions: [], remaining: 0 } },
    { generationId: "empty-next", count: 1 },
  );
  navigationStore.init(client, capability("empty-next"));
  await whenSectionSettled();
  const controller = createNeedsYouController();
  expect(controller.getSnapshot().choices).toEqual([]);
  expect(controller.getSnapshot().nextRef).toBeNull();
  expect(controller.getSnapshot().canLoadMore).toBe(false);

  await controller.next();
  await controller.next();

  expect(reads).toEqual([{ offset: 0, limit: 50 }]);
  expect(
    [...navigationStore.getState().resources.values()].some(
      (resource) =>
        resource.key.kind === "section" &&
        resource.key.section === "needs_you" &&
        resource.key.offset === 0 &&
        resource.data !== null &&
        !resource.loading,
    ),
  ).toBe(true);
  expect(window.location.pathname).toBe("/");
  expect(workspaceStore.getState().mainPane()?.type).not.toBe("session");
  controller.dispose();
});

test("more than eight overlapping pages retain server order, deduplicate, and wrap only at complete end", async () => {
  const firstPage = Array.from({ length: 50 }, (_, index) => `local:item-${index}`);
  const secondPage = ["local:item-49", ...Array.from({ length: 9 }, (_, index) => `local:item-${index + 50}`)];
  const { client, reads: requests } = needsYouClient(
    {
      0: { sessions: firstPage, remaining: 9 },
      50: { sessions: secondPage, remaining: 0 },
    },
    { generationId: "overlap-pages", count: 59 },
  );
  navigationStore.init(client, capability("overlap-pages"));
  await whenSectionSettled();
  window.history.replaceState({}, "", "/s/local%3Aitem-0");
  workspaceStore.getState().openPane("session", { ref: "local:item-0" });
  const controller = createNeedsYouController();
  expect(controller.getSnapshot().choices.map((choice) => choice.summary.ref)).toEqual(firstPage);
  expect(controller.getSnapshot().nextRef).toBe("local:item-1");
  await controller.loadMore();
  expect(requests).toEqual([
    { offset: 0, limit: 50 },
    { offset: 50, limit: 50 },
  ]);
  expect(controller.getSnapshot().choices.map((choice) => choice.summary.ref)).toEqual([
    ...firstPage,
    ...secondPage.slice(1),
  ]);
  expect(controller.getSnapshot().choices).toHaveLength(59);

  const lastId = workspaceStore.getState().openPane("session", { ref: "local:item-58" });
  window.history.replaceState({}, "", "/s/local%3Aitem-58");
  const beforeWrap = window.history.length;
  await controller.next();
  expect(window.location.pathname).toBe("/s/local%3Aitem-0");
  const first = workspaceStore
    .getState()
    .panes.find((pane) => (pane.params as { ref?: string } | undefined)?.ref === "local:item-0");
  expect(workspaceStore.getState().focusedPaneId).toBe(first?.id);
  expect(workspaceStore.getState().focusedPaneId).not.toBe(lastId);
  expect(window.history.length).toBe(beforeWrap + 1);
  expect(requests).toEqual([
    { offset: 0, limit: 50 },
    { offset: 50, limit: 50 },
  ]);
  controller.dispose();
});

test("a complete self-only page has no next target and is not mistaken for remaining data", async () => {
  const { client, offsets: sectionReads } = needsYouClient(
    { 0: { sessions: ["local:a"], remaining: 0 } },
    { generationId: "self-complete", count: 1 },
  );
  navigationStore.init(client, capability("self-complete"));
  await whenSectionSettled();
  window.history.replaceState({}, "", "/s/local%3Aa");
  workspaceStore.getState().openPane("session", { ref: "local:a" });
  const controller = createNeedsYouController();
  expect(controller.getSnapshot().choices.map((choice) => choice.summary.ref)).toEqual(["local:a"]);
  expect(controller.getSnapshot().nextRef).toBeNull();
  expect(controller.getSnapshot().canLoadMore).toBe(false);
  const historyLength = window.history.length;
  await controller.next();
  expect(sectionReads).toEqual([0]);
  expect(window.location.pathname).toBe("/s/local%3Aa");
  expect(window.history.length).toBe(historyLength);
  controller.dispose();
});

test("disposing the controller while a page waits prevents its late navigation", async () => {
  const page = await heldNeedsYouPage("local:b", "dispose-pending");
  const a = workspaceStore.getState().openPane("session", { ref: "local:a" });
  workspaceStore.getState().focusPane(a);
  window.history.replaceState({}, "", "/s/local%3Aa");
  const controller = createNeedsYouController();
  const before = { path: window.location.pathname, history: window.history.length };
  const pending = controller.next();
  controller.dispose();
  controller.dispose();
  page.release();
  await pending;
  expect(window.location.pathname).toBe(before.path);
  expect(window.history.length).toBe(before.history);
  expect(workspaceStore.getState().focusedPaneId).toBe(a);
});

test("a cascade leaf round trip cancels held Next without replacing its reader lifetime", async () => {
  const page = await heldNeedsYouPage();
  const rootId = workspaceStore.getState().openPane("session", { ref: "local:root" });
  const sourceId = enterAgentCascade(
    activityDelegate({ ownerRef: "local:root", childRef: "local:a", delegateId: "first" }),
    rootId,
  );
  const original = pane(sourceId);
  const lifetime = conversationPaneLifetime(original);
  expect(focusedSessionRef()).toBe("local:a");
  const controller = createNeedsYouController();
  try {
    const before = routePosition();
    const pending = controller.next();
    expect(
      enterAgentCascade(activityDelegate({ ownerRef: "local:a", childRef: "local:x", delegateId: "second" }), sourceId),
    ).toBe(sourceId);
    expect(focusedSessionRef()).toBe("local:x");
    popAgentCascade(sourceId, "local:a");
    expect(focusedSessionRef()).toBe("local:a");
    const returned = pane(sourceId);
    page.release();
    await pending;
    expect(routePosition()).toEqual(before);
    expect(workspaceStore.getState().focusedPaneId).toBe(sourceId);
    expect(pane(sourceId)).toBe(returned);
    expect(conversationPaneLifetime(returned)).toBe(lifetime);
    expect(lifetime.alive).toBe(true);
    expect(workspaceStore.getState().panes.map((item) => item.id)).toEqual([rootId, sourceId]);
  } finally {
    controller.dispose();
  }
});

test("a same-pane role round trip cancels held Next even with the original ref restored", async () => {
  const page = await heldNeedsYouPage();
  const sourceId = workspaceStore.getState().openPane("session", { ref: "local:a" });
  const original = pane(sourceId);
  const lifetime = conversationPaneLifetime(original);
  const controller = createNeedsYouController();
  try {
    const before = routePosition();
    const pending = controller.next();
    expect(workspaceStore.getState().retypePane(original, "transcript", original.params)).toBe(true);
    expect(pane(sourceId).type).toBe("transcript");
    expect(workspaceStore.getState().focusedPaneId).toBe(sourceId);
    expect(workspaceStore.getState().retypePane(pane(sourceId), "session", original.params)).toBe(true);
    const returned = pane(sourceId);
    expect(focusedSessionRef()).toBe("local:a");
    page.release();
    await pending;
    expect(routePosition()).toEqual(before);
    expect(workspaceStore.getState().focusedPaneId).toBe(sourceId);
    expect(workspaceStore.getState().panes).toEqual([returned]);
    expect(pane(sourceId)).toBe(returned);
    expect(conversationPaneLifetime(returned)).toBe(lifetime);
    expect(lifetime.alive).toBe(true);
  } finally {
    controller.dispose();
  }
});

test("closing the source disposes its lifetime and held Next cannot recreate it", async () => {
  const page = await heldNeedsYouPage();
  const sourceId = workspaceStore.getState().openPane("session", { ref: "local:a" });
  const lifetime = conversationPaneLifetime(pane(sourceId));
  const controller = createNeedsYouController();
  try {
    const before = routePosition();
    const pending = controller.next();
    workspaceStore.getState().closePane(sourceId);
    expect(lifetime.alive).toBe(false);
    page.release();
    await pending;
    expect(routePosition()).toEqual(before);
    expect(workspaceStore.getState().panes).toEqual([]);
    expect(workspaceStore.getState().focusedPaneId).toBeNull();
    expect(lifetime.alive).toBe(false);
  } finally {
    controller.dispose();
  }
});

test.each(["push", "replace", "away-back", "same-path-back", "same-path-back-then-push-then-replace"] as const)(
  "an independent %s route transition cancels held Next while its source is still focused",
  async (transition) => {
    const page = await heldNeedsYouPage();
    const sourceId = workspaceStore.getState().openPane("session", { ref: "local:a" });
    const source = pane(sourceId);
    window.history.replaceState({ entry: "source" }, "", "/s/local%3Aa");
    const controller = createNeedsYouController();
    let traversedBack = false;
    try {
      const pending = controller.next();
      if (transition === "same-path-back-then-push-then-replace") {
        window.history.pushState({ samePathEntry: true }, "", "/s/local%3Aa");
        const popped = new Promise<void>((resolve) =>
          window.addEventListener("popstate", () => resolve(), { once: true }),
        );
        window.history.back();
        await popped;
        const acceptedPaths: string[] = [];
        navigate("/s/local%3Ax");
        acceptedPaths.push(window.location.pathname);
        navigate("/s/local%3Aa", { replace: true });
        acceptedPaths.push(window.location.pathname);
        expect(acceptedPaths).toEqual(["/s/local%3Ax", "/s/local%3Aa"]);
      } else if (transition === "same-path-back") {
        window.history.pushState({ entry: "second" }, "", "/s/local%3Aa");
        const popped = new Promise<void>((resolve) =>
          window.addEventListener("popstate", () => resolve(), { once: true }),
        );
        window.history.back();
        await popped;
        traversedBack = true;
        expect(window.history.state).toEqual({ entry: "source" });
      } else {
        navigate("/s/local%3Ax", { replace: transition === "replace" });
        expect(window.location.pathname).toBe("/s/local%3Ax");
        if (transition === "away-back") {
          navigate("/s/local%3Aa", { replace: true });
          expect(window.location.pathname).toBe("/s/local%3Aa");
        }
      }
      expect(workspaceStore.getState().focusedPaneId).toBe(sourceId);
      const accepted = routePosition();
      page.release();
      await pending;
      expect(routePosition()).toEqual(accepted);
      expect(workspaceStore.getState().focusedPaneId).toBe(sourceId);
      expect(workspaceStore.getState().panes).toEqual([source]);
      expect(pane(sourceId)).toBe(source);
    } finally {
      controller.dispose();
      if (traversedBack) {
        const returned = new Promise<void>((resolve) =>
          window.addEventListener("popstate", () => resolve(), { once: true }),
        );
        window.history.forward();
        await returned;
      }
    }
  },
);

test.each(["settled-modal", "batched-attribute", "palette", "append-remove"] as const)(
  "%s closure keeps old Next cancelled but permits a new deliberate action",
  async (transition) => {
    const page = await heldNeedsYouPage();
    const sourceId = workspaceStore.getState().openPane("session", { ref: "local:a" });
    window.history.replaceState({}, "", "/s/local%3Aa");
    const modal = document.createElement("div");
    document.body.append(modal);
    const controller = createNeedsYouController();
    try {
      const before = routePosition();
      const pending = controller.next();
      if (transition === "palette") {
        openPalette();
        expect(controller.getSnapshot().blocked).toBe(true);
        closePalette();
      } else if (transition === "append-remove") {
        const transient = document.createElement("div");
        transient.setAttribute("aria-modal", "true");
        document.body.append(transient);
        transient.remove();
      } else {
        modal.setAttribute("aria-modal", "true");
        if (transition === "settled-modal") await whenBlocked(controller, true);
        modal.setAttribute("aria-modal", "false");
        if (transition === "settled-modal") await whenBlocked(controller, false);
      }
      page.release();
      await pending;
      expect(controller.getSnapshot().blocked).toBe(false);
      expect(routePosition()).toEqual(before);
      expect(workspaceStore.getState().focusedPaneId).toBe(sourceId);
      expect(workspaceStore.getState().panes.map((item) => item.id)).toEqual([sourceId]);

      await controller.next();
      expect(window.location.pathname).toBe("/s/local%3Ab");
      expect(window.history.length).toBe(before.historyLength + 1);
      const destination = pane(workspaceStore.getState().focusedPaneId ?? "");
      expect(destination.params).toEqual({ ref: "local:b" });
      expect(destination.id).not.toBe(sourceId);
      expect(page.offsets).toEqual([0]);
    } finally {
      controller.dispose();
      modal.remove();
      closePalette();
    }
  },
);

test("non-modal popover mutations leave a held Next free to navigate", async () => {
  const page = await heldNeedsYouPage();
  const sourceId = workspaceStore.getState().openPane("session", { ref: "local:a" });
  window.history.replaceState({}, "", "/s/local%3Aa");
  const controller = createNeedsYouController();
  const popover = document.createElement("div");
  try {
    const before = window.history.length;
    const pending = controller.next();
    popover.setAttribute("role", "menu");
    document.body.append(popover);
    popover.setAttribute("aria-modal", "false");
    popover.append(document.createElement("span"));
    popover.remove();
    page.release();
    await pending;
    expect(controller.getSnapshot().blocked).toBe(false);
    expect(window.location.pathname).toBe("/s/local%3Ab");
    expect(window.history.length).toBe(before + 1);
    expect(workspaceStore.getState().focusedPaneId).not.toBe(sourceId);
    expect(pane(workspaceStore.getState().focusedPaneId ?? "").params).toEqual({ ref: "local:b" });
    expect(page.offsets).toEqual([0]);
  } finally {
    controller.dispose();
    popover.remove();
  }
});

test("the modal-open counter advances on every modal open, including a transient one, and not on closes", async () => {
  const controller = createNeedsYouController();
  const modal = document.createElement("div");
  const transient = document.createElement("div");
  transient.setAttribute("aria-modal", "true");
  try {
    const initial = controller.getSnapshot().modalOpenCount;
    modal.setAttribute("aria-modal", "true");
    document.body.append(modal);
    await whenBlocked(controller, true);
    expect(controller.getSnapshot().modalOpenCount).toBe(initial + 1);

    // A close is invisible to the counter, which keeps an older dialog's close
    // from consuming a pending palette selection.
    modal.setAttribute("aria-modal", "false");
    await whenBlocked(controller, false);
    expect(controller.getSnapshot().modalOpenCount).toBe(initial + 1);

    // An open and close in one mutation batch still advance the counter and
    // refresh the snapshot even though the public blocked flag never changes.
    const notifications = vi.fn();
    const unsubscribe = controller.subscribe(notifications);
    document.body.append(transient);
    transient.remove();
    await Promise.resolve();
    expect(controller.getSnapshot().blocked).toBe(false);
    expect(controller.getSnapshot().modalOpenCount).toBe(initial + 2);
    expect(notifications).not.toHaveBeenCalled();
    unsubscribe();

    // A modal opening while another is already open is still a new open intent,
    // and it notifies so a pending selection can cancel while still blocked.
    modal.setAttribute("aria-modal", "true");
    await whenBlocked(controller, true);
    const withOneOpen = controller.getSnapshot().modalOpenCount;
    const notified = vi.fn();
    const unsubscribeNotified = controller.subscribe(notified);
    const second = document.createElement("div");
    second.setAttribute("aria-modal", "true");
    document.body.append(second);
    await Promise.resolve();
    expect(controller.getSnapshot().modalOpenCount).toBe(withOneOpen + 1);
    expect(notified).toHaveBeenCalledTimes(1);
    second.remove();
    await Promise.resolve();
    expect(controller.getSnapshot().modalOpenCount).toBe(withOneOpen + 1);
    unsubscribeNotified();

    modal.setAttribute("aria-modal", "false");
    await whenBlocked(controller, false);
    expect(controller.getSnapshot().modalOpenCount).toBe(withOneOpen + 1);
  } finally {
    controller.dispose();
    modal.remove();
    transient.remove();
  }
});

test("an aria-modal that flips true and back before the observer runs still counts as an open", async () => {
  const older = document.createElement("div");
  older.setAttribute("aria-modal", "true");
  document.body.append(older);
  const flip = document.createElement("div");
  document.body.append(flip);
  const controller = createNeedsYouController();
  try {
    const initial = controller.getSnapshot().modalOpenCount;
    const notifications = vi.fn();
    const unsubscribe = controller.subscribe(notifications);
    // The observer delivers two records for this element, with old values
    // absent and "true", but by the time it runs the element reads "false".
    // Neither record's current value can prove the open, so the pair must.
    flip.setAttribute("aria-modal", "true");
    flip.setAttribute("aria-modal", "false");
    await Promise.resolve();
    expect(controller.getSnapshot().modalOpenCount).toBe(initial + 1);
    expect(notifications).toHaveBeenCalledTimes(1);
    // The older dialog is still open, so the preserved state is still blocked.
    expect(controller.getSnapshot().blocked).toBe(true);
    expect(older.getAttribute("aria-modal")).toBe("true");

    // The mirror: a plain close never advances the counter.
    older.setAttribute("aria-modal", "false");
    await whenBlocked(controller, false);
    expect(controller.getSnapshot().modalOpenCount).toBe(initial + 1);
    unsubscribe();
  } finally {
    controller.dispose();
    older.remove();
    flip.remove();
  }
});

test("same-generation reconnect refreshes later choices without reviving route-cancelled Next", async () => {
  const client = new FakeClient("ready");
  const initialization = await client.connect();
  const entered = deferred<void>();
  const response = deferred<void>();
  const reads: Array<{ offset: number; revision: number }> = [];
  let revision = 1;
  client.on("evener/navigation/read", async (params) => {
    const requestedRevision = revision;
    if (params.resource === "manifest") {
      return wireSnapshot(
        params,
        manifest({ sections: { live: { count: 0 }, needs_you: { count: 3 }, pin_sections: { count: 0 } } }),
        `"manifest-${requestedRevision}"`,
        requestedRevision,
      );
    }
    if (params.resource !== "section" || params.section !== "needs_you") {
      throw new Error(`Unexpected navigation resource ${params.resource}`);
    }
    const offset = params.offset ?? -1;
    reads.push({ offset, revision: requestedRevision });
    if (offset === 2 && requestedRevision === 1) {
      entered.resolve();
      await response.promise;
    }
    return wireSnapshot(
      params,
      {
        sessions: [
          {
            ref:
              offset === 0
                ? "local:a"
                : offset === 1
                  ? requestedRevision === 1
                    ? "local:c"
                    : "local:updated"
                  : "local:b",
          },
        ],
        remaining: offset === 0 ? 2 : offset === 1 ? 1 : 0,
      },
      `"page-${offset}-${requestedRevision}"`,
      requestedRevision,
    );
  });
  navigationStore.init(client, capability());
  await whenSectionSettled();
  const sourceId = workspaceStore.getState().openPane("session", { ref: "local:c" });
  const source = pane(sourceId);
  window.history.replaceState({}, "", "/s/local%3Ac");
  const controller = createNeedsYouController();
  try {
    await controller.loadMore();
    expect(reads).toEqual([
      { offset: 0, revision: 1 },
      { offset: 1, revision: 1 },
    ]);
    expect(controller.getSnapshot().choices.map((choice) => choice.summary.ref)).toEqual(["local:a", "local:c"]);
    const generation = navigationStore.getState().clientGenerationID;
    const pending = controller.next();
    await entered.promise;
    navigate("/s/local%3Ax");
    const accepted = routePosition();
    client.emitStateChange("reconnecting");
    revision = 2;
    client.emitReady({ ...initialization, navigation: { ...capability(), sequence: 1 } });
    response.resolve();
    await pending;
    await whenNavigation((state) => {
      const sections = [...state.resources.values()].filter((resource) => resource.key.kind === "section");
      return (
        sections.length === 3 &&
        sections.every((resource) => resource.loadedRevision === 2 && !resource.loading && !resource.stale)
      );
    });
    expect(navigationStore.getState().clientGenerationID).toBe(generation);
    expect(navigationStore.getState().protocolError).toBeNull();
    expect(reads).toContainEqual({ offset: 1, revision: 2 });
    expect(controller.getSnapshot().choices.map((choice) => choice.summary.ref)).toEqual([
      "local:a",
      "local:updated",
      "local:b",
    ]);
    expect(controller.getSnapshot().choices.every((choice) => choice.selectable)).toBe(true);
    expect(routePosition()).toEqual(accepted);
    expect(workspaceStore.getState().focusedPaneId).toBe(sourceId);
    expect(workspaceStore.getState().panes).toEqual([source]);
    expect(pane(sourceId)).toBe(source);
  } finally {
    controller.dispose();
  }
});

test("dispose releases each real store, route, window and modal observer subscription exactly once", async () => {
  const navigationReleases: Array<ReturnType<typeof vi.fn>> = [];
  const workspaceReleases: Array<ReturnType<typeof vi.fn>> = [];
  const paletteReleases: Array<ReturnType<typeof vi.fn>> = [];
  const routeReleases: Array<ReturnType<typeof vi.fn>> = [];
  const subscribeNavigation = navigationStore.subscribe;
  const subscribeWorkspace = workspaceStore.subscribe;
  const subscribePalette = paletteStore.subscribe;
  const observeRoute = routing.observeRouteHistory;
  vi.spyOn(navigationStore, "subscribe").mockImplementation((listener) => {
    const release = vi.fn(subscribeNavigation(listener));
    navigationReleases.push(release);
    return release;
  });
  vi.spyOn(workspaceStore, "subscribe").mockImplementation((listener) => {
    const release = vi.fn(subscribeWorkspace(listener));
    workspaceReleases.push(release);
    return release;
  });
  vi.spyOn(paletteStore, "subscribe").mockImplementation((listener) => {
    const release = vi.fn(subscribePalette(listener));
    paletteReleases.push(release);
    return release;
  });
  vi.spyOn(routing, "observeRouteHistory").mockImplementation((listener) => {
    const release = vi.fn(observeRoute(listener));
    routeReleases.push(release);
    return release;
  });
  const addListener = vi.spyOn(window, "addEventListener");
  const removeListener = vi.spyOn(window, "removeEventListener");
  const observe = vi.spyOn(MutationObserver.prototype, "observe");
  const disconnect = vi.spyOn(MutationObserver.prototype, "disconnect");
  const controller = createNeedsYouController();
  const modal = document.createElement("div");
  try {
    const releases = [navigationReleases, workspaceReleases, paletteReleases, routeReleases];
    for (const group of releases) {
      expect(group).toHaveLength(1);
      expect(group[0]).not.toHaveBeenCalled();
    }
    const popListeners = addListener.mock.calls.filter(([type]) => type === "popstate");
    expect(popListeners).toHaveLength(1);
    expect(observe).toHaveBeenCalledTimes(1);
    expect(observe.mock.calls[0]?.[0]).toBe(document.documentElement);
    expect(disconnect).not.toHaveBeenCalled();
    const original = controller.getSnapshot();
    const notifications = vi.fn();
    const unsubscribe = controller.subscribe(notifications);
    modal.setAttribute("aria-modal", "true");
    document.body.append(modal);
    await whenBlocked(controller, true);
    expect(controller.getSnapshot()).not.toBe(original);
    expect(notifications).toHaveBeenCalledTimes(1);
    const blocked = controller.getSnapshot();
    expect(controller.getSnapshot()).toBe(blocked);
    unsubscribe();
    controller.dispose();
    controller.dispose();
    for (const group of releases) expect(group[0]).toHaveBeenCalledTimes(1);
    expect(disconnect).toHaveBeenCalledTimes(1);
    expect(disconnect.mock.contexts[0]).toBe(observe.mock.contexts[0]);
    expect(removeListener.mock.calls.filter(([type]) => type === "popstate")).toEqual([
      ["popstate", popListeners[0]?.[1]],
    ]);
    openPalette();
    navigate("/s/local%3Ax");
    expect(controller.getSnapshot()).toBe(blocked);
    expect(notifications).toHaveBeenCalledTimes(1);
  } finally {
    controller.dispose();
    modal.remove();
    closePalette();
    vi.restoreAllMocks();
  }
});

test("creating a controller without subscribing registers no observer or subscription", () => {
  const navigationSubscribe = vi.spyOn(navigationStore, "subscribe");
  const workspaceSubscribe = vi.spyOn(workspaceStore, "subscribe");
  const paletteSubscribe = vi.spyOn(paletteStore, "subscribe");
  const observeRoute = vi.spyOn(routing, "observeRouteHistory");
  const addListener = vi.spyOn(window, "addEventListener");
  const observe = vi.spyOn(MutationObserver.prototype, "observe");
  const controller = createNeedsYouController({ observeOnSubscribe: true });
  try {
    expect(navigationSubscribe).not.toHaveBeenCalled();
    expect(workspaceSubscribe).not.toHaveBeenCalled();
    expect(paletteSubscribe).not.toHaveBeenCalled();
    expect(observeRoute).not.toHaveBeenCalled();
    expect(addListener.mock.calls.filter(([type]) => type === "popstate")).toEqual([]);
    expect(observe).not.toHaveBeenCalled();
    controller.dispose();
    expect(controller.disposed).toBe(true);
  } finally {
    controller.dispose();
    vi.restoreAllMocks();
  }
});

test.each([
  {
    name: "the focused pane cycling A to X to A",
    ref: "local:b",
    generation: "source-roundtrip",
    expectedGeneration: "source-roundtrip",
    setup: () => {
      const focus = workspaceStore.getState().openPane("session", { ref: "local:a" });
      const other = workspaceStore.getState().openPane("session", { ref: "local:x" });
      workspaceStore.getState().focusPane(focus);
      return {
        sourceId: focus,
        cancel: () => {
          workspaceStore.getState().focusPane(other);
          workspaceStore.getState().focusPane(focus);
        },
      };
    },
  },
  {
    name: "a client generation replacement",
    ref: "local:b",
    generation: "old-generation",
    expectedGeneration: "new-generation",
    setup: () => {
      const focus = workspaceStore.getState().openPane("session", { ref: "local:a" });
      workspaceStore.getState().focusPane(focus);
      window.history.replaceState({}, "", "/s/local%3Aa");
      return {
        sourceId: focus,
        cancel: async () => {
          const { client: replacement } = needsYouClient(
            { 0: { sessions: ["local:c"], remaining: 0 } },
            { generationId: "new-generation", count: 1 },
          );
          navigationStore.init(replacement, capability("new-generation"));
          await whenSectionSettled();
        },
      };
    },
  },
  // A cascade can rebind its focused leaf to a different backing session behind
  // identical params (a resume retypes it in place). A pending Next captured
  // before that must not act for the reader that was replaced.
  {
    name: "the focused cascade rebinding its leaf",
    ref: "local:target",
    generation: "cascade-rebind",
    expectedGeneration: "cascade-rebind",
    setup: () => {
      const sourceId = workspaceStore
        .getState()
        .openPane(
          "sessionZoom",
          { ref: "local:leaf", source: { type: "session", params: { ref: "local:leaf" } }, edges: [] },
          { slot: "main" },
        );
      workspaceStore.getState().focusPane(sourceId);
      const record = pane(sourceId);
      const lifetime = conversationPaneLifetime(record);
      lifetime.resolvedSessions.set("local:leaf", "session-before");
      return {
        sourceId,
        cancel: () => reconcileCascadeBinding(record, "local:leaf", "session-after"),
      };
    },
  },
  // Clear replaces the focused thread's identity in place: same pane, ref,
  // route and navigation generation. A pending Next captured before that must
  // not take focus when its page finally arrives.
  {
    name: "the focused session cleared in place",
    ref: "local:target",
    generation: "cleared-source",
    expectedGeneration: "cleared-source",
    setup: () => {
      const sourceId = workspaceStore.getState().openPane("session", { ref: "local:a" });
      workspaceStore.getState().focusPane(sourceId);
      const model = { threadId: "thread-a", instanceId: "instance-before-clear" } as unknown as ThreadModel;
      threadsStore.setState({ threads: new Map([["local:a", model]]) });
      return {
        sourceId,
        cancel: () => {
          // What a clear publishes: the same thread with a different fused identity.
          threadsStore.setState({
            threads: new Map([["local:a", { ...model, instanceId: "instance-after-clear" }]]),
          });
        },
      };
    },
  },
])("a held Next is cancelled by $name", async (row) => {
  const page = await heldNeedsYouPage(row.ref, row.generation);
  const { sourceId, cancel } = row.setup();
  const controller = createNeedsYouController();
  try {
    const before = routePosition();
    const pending = controller.next();
    await cancel();
    page.release();
    await pending;
    expect(navigationStore.getState().clientGenerationID).toBe(row.expectedGeneration);
    expect(routePosition()).toEqual(before);
    expect(workspaceStore.getState().focusedPaneId).toBe(sourceId);
    expect(page.reads).toEqual([{ offset: 0, limit: 50 }]);
  } finally {
    controller.dispose();
  }
});

// A retry of a populated page keeps its rows and clears the error while it is in
// flight. If demand went away then, the control would unmount and its visibility
// effect would cancel the navigation that started the retry.
test("a populated page's retry keeps demand available while it is in flight", async () => {
  const { client } = needsYouClient(
    { 0: { sessions: [needsYouRow("local:a")], remaining: 0 } },
    { generationId: "retrying-page", count: 1 },
  );
  navigationStore.init(client, capability("retrying-page"));
  await whenSectionSettled();
  const pageKey = { kind: "section", section: "needs_you", offset: 0, limit: 50 } as const;
  const page = navigationStore.getState().resources.get(keyID(pageKey));
  if (!page) throw new Error("missing needs-you page");
  const resources = new Map(navigationStore.getState().resources);
  resources.set(keyID(pageKey), { ...page, loading: true, stale: true, error: null });
  const visibleResourceKeys = new Set(navigationStore.getState().visibleResourceKeys);
  visibleResourceKeys.add(keyID(pageKey));
  navigationStore.setState({ resources, visibleResourceKeys });

  const controller = createNeedsYouController();
  expect(controller.getSnapshot().canLoadMore).toBe(true);
  controller.dispose();
});

// A settled page owns completion. The manifest refreshes on its own schedule,
// so its count can lag behind a queue that has drained; letting it keep demand
// alive offers Next and Load more over a finished queue, and pressing them
// finds nothing.
test("a settled needs-you page completes the queue despite a larger manifest count", async () => {
  const { client, offsets: sectionOffsets } = needsYouClient(
    { 0: { sessions: ["local:a", "local:b"], remaining: 0 } },
    { generationId: "settled-completion", count: 3 },
  );
  navigationStore.init(client, capability("settled-completion"));
  await whenSectionSettled();

  const controller = createNeedsYouController();
  try {
    expect(controller.getSnapshot().canLoadMore).toBe(false);
    const readsAfterSettle = sectionOffsets.length;
    await controller.loadMore();
    expect(sectionOffsets).toHaveLength(readsAfterSettle);

    // The settled rows still navigate: completion ends demand, not the queue.
    await controller.next();
    expect(window.location.pathname).toBe("/s/local%3Aa");
  } finally {
    controller.dispose();
  }
});

// Next has its own demand path. A settled one-row queue with focus on that row
// leaves Next no target, and the lagging manifest count must not send it
// looking past the section's own end.
test("next at the end of a settled one-row queue spends no page read", async () => {
  const { client, offsets: sectionOffsets } = needsYouClient(
    { 0: { sessions: ["local:only"], remaining: 0 } },
    { generationId: "settled-one-row", count: 3 },
  );
  navigationStore.init(client, capability("settled-one-row"));
  await whenSectionSettled();
  const only = workspaceStore.getState().openPane("session", { ref: "local:only" });
  workspaceStore.getState().focusPane(only);

  const controller = createNeedsYouController();
  try {
    expect(controller.getSnapshot().nextRef).toBeNull();
    const readsBefore = sectionOffsets.length;
    await controller.next();
    expect(sectionOffsets).toHaveLength(readsBefore);
    expect(window.location.pathname).not.toContain("local%3Aonly");
  } finally {
    controller.dispose();
  }
});

// Mod+J works before the first connection arrives. Navigation has no client
// then, so the demand that activation asks for cannot run; the activation is
// void-ed by its callers, so a rejection here would be unhandled.
test("an activation before navigation initializes neither rejects nor navigates", async () => {
  const controller = createNeedsYouController();
  const before = window.location.pathname;
  try {
    await expect(controller.next()).resolves.toBeUndefined();
    expect(window.location.pathname).toBe(before);
  } finally {
    controller.dispose();
  }
});

// A Dockview popout is a separate document. A modal opened there while Next is
// waiting for a page has to block (and cancel) that action; watching only the
// opener's document let the late page navigate away and dismiss the dialog.
test("a modal in the focused reader's own document blocks a pending next", async () => {
  const page = await heldNeedsYouPage("local:target", "popout-modal");
  const a = workspaceStore.getState().openPane("session", { ref: "local:a" });
  workspaceStore.getState().focusPane(a);
  const controller = createNeedsYouController();
  const before = { path: window.location.pathname, history: window.history.length };
  const pending = controller.next();

  // The reader is adopted into a popout, and a dialog opens there.
  const popout = document.implementation.createHTMLDocument("popout");
  const dialog = popout.createElement("div");
  dialog.setAttribute("aria-modal", "true");
  popout.body.appendChild(dialog);
  chromeStore.getState().setPaneDocumentFor(a, popout);
  await Promise.resolve();
  expect(controller.getSnapshot().blocked).toBe(true);

  page.release();
  await pending;
  expect(workspaceStore.getState().focusedPaneId).toBe(a);
  expect(window.location.pathname).toBe(before.path);
  expect(window.history.length).toBe(before.history);
  controller.dispose();
});

// A Dockview popout is a separate window with its own constructors, so an
// opener-realm `instanceof Element` rejects every node the popout creates.
// An iframe is the only jsdom document with a distinct realm;
// `createHTMLDocument` shares the opener's constructors and cannot catch this.
test("a transient modal in a real popout window cancels a pending next", async () => {
  const page = await heldNeedsYouPage("local:target", "popout-realm");
  const a = workspaceStore.getState().openPane("session", { ref: "local:a" });
  workspaceStore.getState().focusPane(a);
  const frame = document.createElement("iframe");
  document.body.appendChild(frame);
  const popout = frame.contentDocument;
  if (!popout) throw new Error("missing popout document");
  chromeStore.getState().setPaneDocumentFor(a, popout);
  const controller = createNeedsYouController();
  const before = { path: window.location.pathname, history: window.history.length };
  try {
    const pending = controller.next();
    const countBefore = controller.getSnapshot().modalOpenCount;

    // Opened and closed before the observer's callback runs: only the records
    // prove the interaction happened.
    const dialog = popout.createElement("div");
    dialog.setAttribute("aria-modal", "true");
    popout.body.appendChild(dialog);
    dialog.remove();
    await Promise.resolve();
    expect(controller.getSnapshot().modalOpenCount).toBe(countBefore + 1);

    page.release();
    await pending;
    expect(window.location.pathname).toBe(before.path);
    expect(window.history.length).toBe(before.history);
  } finally {
    controller.dispose();
    frame.remove();
  }
});

// A popout can publish its document while another pane is focused, and focusing
// it later writes nothing new to chromeStore. The modal watch has to follow the
// focus itself, or a dialog opened there cannot cancel a pending Next.
test("focusing an already-published popout watches its modals", async () => {
  const page = await heldNeedsYouPage("local:target", "focus-popout");
  const a = workspaceStore.getState().openPane("session", { ref: "ref_a" });
  const b = workspaceStore.getState().openPane("session", { ref: "ref_b" }, { slot: "secondary" });
  workspaceStore.getState().focusPane(a);

  const popout = document.implementation.createHTMLDocument("popout");
  // Published while another pane is focused: nothing new is written later.
  chromeStore.getState().setPaneDocumentFor(b, popout);
  await Promise.resolve();

  const controller = createNeedsYouController();
  const before = { path: window.location.pathname, history: window.history.length };
  const pending = controller.next();

  workspaceStore.getState().focusPane(b);
  await Promise.resolve();
  const dialog = popout.createElement("div");
  dialog.setAttribute("aria-modal", "true");
  popout.body.appendChild(dialog);
  await whenBlocked(controller, true);
  expect(controller.getSnapshot().blocked).toBe(true);

  page.release();
  await pending;
  expect(window.location.pathname).toBe(before.path);
  expect(window.history.length).toBe(before.history);
  controller.dispose();
});

// A dialog in a popout the reader has left must not keep attention navigation
// blocked in the window they came back to.
test("a modal in an unfocused popout stops blocking after focus returns", async () => {
  const { client } = needsYouClient(
    { 0: { sessions: ["local:a"], remaining: 0 } },
    { generationId: "unfocused-modal", count: 1 },
  );
  navigationStore.init(client, capability("unfocused-modal"));
  const a = workspaceStore.getState().openPane("session", { ref: "ref_a" });
  const b = workspaceStore.getState().openPane("session", { ref: "ref_b" }, { slot: "secondary" });
  workspaceStore.getState().focusPane(b);

  const controller = createNeedsYouController();
  const popout = document.implementation.createHTMLDocument("popout");
  const dialog = popout.createElement("div");
  dialog.setAttribute("aria-modal", "true");
  popout.body.appendChild(dialog);
  chromeStore.getState().setPaneDocumentFor(b, popout);
  await whenBlocked(controller, true);
  expect(controller.getSnapshot().blocked).toBe(true);

  workspaceStore.getState().focusPane(a);
  await whenBlocked(controller, false);
  expect(controller.getSnapshot().blocked).toBe(false);
  controller.dispose();
});

test("explicit selection focuses the conversation beside a file while cycling skips it", async () => {
  const page = await heldNeedsYouPage("local:a");
  page.release();
  await whenSectionSettled();
  window.history.replaceState({}, "", "/s/local%3Aa");
  const main = workspaceStore.getState().openPane("session", { ref: "local:a" });
  const preview = workspaceStore.getState().openPane("doc", { session: "local:a", path: "README.md" });
  const controller = createNeedsYouController();
  try {
    expect(workspaceStore.getState().focusedPaneId).toBe(preview);
    expect(controller.getSnapshot().nextRef).toBeNull();
    controller.select("local:a");
    expect(workspaceStore.getState().focusedPaneId).toBe(main);
    expect(pane(preview).slot).toBe("secondary");
  } finally {
    controller.dispose();
  }
});
