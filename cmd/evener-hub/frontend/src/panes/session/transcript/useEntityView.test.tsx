import type { ItemModel, ThreadModel, TurnModel } from "@evener/appwire-client";
import { findEntityView } from "@evener/appwire-client";
import { activityChangedNotification } from "@evener/appwire-client/testing/notifications";
import { subagentResumedFinishedNotification } from "@evener/appwire-client/testing/subagentWireFixtures";
import { act, cleanup, renderHook, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, expect, test } from "vitest";
import { connectionStore, resetConnectionStoreForTests } from "../../../stores/connection";
import { sessionActivitySnapshot, useSessionActivity } from "../../../stores/sessionActivity";
import {
  activityClient,
  activityContext,
  activityDelegate,
  activityJob,
  activitySummary,
} from "../../../stores/sessionActivityTestUtils";
import { resetThreadsStoreForTests, threadsStore } from "../../../stores/threads";
import { useEntityView } from "./useEntityView";

const SESSION_REF = "local:s";

function watchItem(overrides: Partial<ItemModel> = {}): ItemModel {
  return {
    id: "watch-item",
    turnId: "turn-1",
    position: { entry: 1, item: 1 },
    type: "commandExecution",
    text: "",
    toolName: "job_watch",
    argumentsJSON: '{"job_id":"job_x"}',
    output: '{"watch_id":"watch_x","deliveries":1}',
    raw: { watch_id: "watch_x", watching: true, deliveries: 1 },
    status: "completed",
    ...overrides,
  };
}

function prose(text: string): ItemModel {
  return {
    id: "prose-item",
    turnId: "turn-1",
    type: "agentMessage",
    text,
    status: "completed",
  };
}

function turn(items: ItemModel[]): TurnModel {
  return { id: "turn-1", status: "completed", items };
}

function thread(turns: TurnModel[], overrides: Partial<ThreadModel> = {}): ThreadModel {
  return { ref: SESSION_REF, turns, ...overrides } as unknown as ThreadModel;
}

beforeEach(() => resetConnectionStoreForTests());
afterEach(() => {
  cleanup();
  resetConnectionStoreForTests();
  resetThreadsStoreForTests();
});

test("live delegates update without rereading a held page's watch evidence", async () => {
  const client = activityClient();
  connectionStore.getState().connect(client);
  await threadsStore.getState().ensureThread(SESSION_REF);
  const items = [prose("earlier"), watchItem()];
  let reads = 0;
  const page = thread(
    [
      {
        ...turn(items),
        get items() {
          reads++;
          return items;
        },
      },
    ],
    { threadId: "owner" },
  );
  const { result } = renderHook(() => useEntityView(SESSION_REF, page, true));
  await waitFor(() => expect(sessionActivitySnapshot(client, SESSION_REF, "subtree")?.delegates.complete).toBe(true));
  const watch = () => findEntityView(result.current.entities, "watch", "watch_x", SESSION_REF);
  expect(watch()?.kind).toBe("watch");
  expect(reads).toBeGreaterThan(0);
  reads = 0;
  const update = subagentResumedFinishedNotification();
  if (update.method !== "evener/delegate/updated") throw new Error("Expected a delegate update");
  const { delegate } = update.params;
  act(() => client.emitNotification({ ...update, params: { delegate, ref: SESSION_REF, threadId: "owner" } }));
  expect(findEntityView(result.current.entities, "delegate", delegate.delegateId, SESSION_REF)).toMatchObject({
    stable: { terminal: true },
  });
  expect(watch()?.kind).toBe("watch");
  expect(reads).toBe(0);
});

test("summary counts refresh without waking inline tools, but a retained session updates them", async () => {
  const client = activityClient();
  connectionStore.getState().connect(client);
  const model = thread([], { threadId: "owner" });
  let renders = 0;
  const { result } = renderHook(() => {
    renders++;
    return useEntityView(SESSION_REF, model);
  });
  const delegate = () =>
    findEntityView(result.current.entities, "delegate", activityDelegate().delegateId, SESSION_REF);
  await waitFor(() => expect(delegate()).toMatchObject({ ended: false }));
  const target = { ref: SESSION_REF, threadId: "owner" };
  const refresh = () => act(async () => client.emitNotification(activityChangedNotification(target, ["summary"])));
  let retained = false;
  client.on("evener/thread/activity/read", ({ ref, scope }) => {
    const summary = activitySummary(ref, scope);
    summary.jobs.active = 1;
    if (retained) summary.context.availability = "retained";
    return summary;
  });
  renders = 0;
  await refresh();
  for (const scope of ["session", "subtree"] as const) {
    expect(sessionActivitySnapshot(client, SESSION_REF, scope)?.summary?.jobs.active).toBe(1);
  }
  expect.soft(renders).toBe(0);
  retained = true;
  await refresh();
  expect(delegate()).toMatchObject({ ended: true });
});

test("prose-only turn replacement preserves the derived map identity", () => {
  const watch = watchItem();
  const firstModel = thread([turn([prose("first"), watch])]);
  const { result, rerender } = renderHook(({ model }) => useEntityView(SESSION_REF, model), {
    initialProps: { model: firstModel },
  });
  const firstView = result.current.entities;

  rerender({ model: thread([turn([prose("replacement prose"), { ...watch }])]) });

  expect(result.current.entities).toBe(firstView);
  expect(findEntityView(result.current.entities, "watch", "watch_x", SESSION_REF)?.kind).toBe("watch");
});

test("completed watch output enrichment rebuilds the derived map", () => {
  const firstItem = watchItem();
  const { result, rerender } = renderHook(({ model }) => useEntityView(SESSION_REF, model), {
    initialProps: { model: thread([turn([firstItem])]) },
  });
  const firstView = result.current.entities;

  rerender({
    model: thread([
      turn([
        {
          ...firstItem,
          output: '{"watch_id":"watch_x","deliveries":2}',
          raw: { watch_id: "watch_x", watching: true, deliveries: 2 },
        },
      ]),
    ]),
  });

  expect(result.current.entities).not.toBe(firstView);
  const entity = findEntityView(result.current.entities, "watch", "watch_x", SESSION_REF);
  if (entity?.kind !== "watch") throw new Error("expected watch entity");
  expect(entity.watch.deliveries).toBe(2);
});

test("raw-only watch summary enrichment rebuilds the derived map", () => {
  const firstItem = watchItem();
  const { result, rerender } = renderHook(({ model }) => useEntityView(SESSION_REF, model), {
    initialProps: { model: thread([turn([firstItem])]) },
  });
  const firstView = result.current.entities;

  rerender({
    model: thread([
      turn([
        {
          ...firstItem,
          raw: { watch_id: "watch_x", watching: true, deliveries: 2 },
        },
      ]),
    ]),
  });

  expect(result.current.entities).not.toBe(firstView);
  const entity = findEntityView(result.current.entities, "watch", "watch_x", SESSION_REF);
  if (entity?.kind !== "watch") throw new Error("expected watch entity");
  expect(entity.watch.deliveries).toBe(2);
});

test("transcript retains its shared collection demand after tab disposal and publishes retained recovery metadata", async () => {
  const client = activityClient();
  const context = { ...activityContext(SESSION_REF), availability: "retained" as const };
  client.on("evener/thread/activity/read", ({ scope }) => ({ ...activitySummary(SESSION_REF, scope), context }));
  client.on("evener/thread/jobs/list", () => ({
    context,
    scope: "session",
    jobs: [activityJob({ ownerRef: SESSION_REF, description: "retained job" })],
    page: { complete: true, issues: [] },
  }));
  connectionStore.getState().connect(client);
  const transcript = renderHook(() => useEntityView(SESSION_REF, thread([])));
  const tab = renderHook(() => useSessionActivity(SESSION_REF, "session", "jobs"));
  await waitFor(() =>
    expect(findEntityView(transcript.result.current.entities, "job", "job_raw", SESSION_REF)).toMatchObject({
      stale: false,
      ended: true,
    }),
  );
  expect(client.calls.filter((c) => c.method === "evener/thread/jobs/list")).toHaveLength(1);
  expect(client.calls.filter((c) => c.method === "evener/thread/delegates/list")).toHaveLength(1);
  expect(client.calls.filter((c) => c.method === "evener/thread/watches/list")).toHaveLength(0);
  tab.unmount();
  client.on("evener/thread/jobs/list", () => {
    throw new Error("temporary source");
  });
  act(() => client.emitNotification(activityChangedNotification({ ref: SESSION_REF, threadId: "owner" }, ["jobs"])));
  await waitFor(() =>
    expect(findEntityView(transcript.result.current.entities, "job", "job_raw", SESSION_REF)).toMatchObject({
      stale: true,
      ended: true,
    }),
  );
  client.on("evener/thread/jobs/list", () => ({
    context,
    scope: "session",
    jobs: [activityJob({ ownerRef: SESSION_REF })],
    page: { complete: true, issues: [] },
  }));
  act(() => client.emitNotification(activityChangedNotification({ ref: SESSION_REF, threadId: "owner" }, ["jobs"])));
  await waitFor(() =>
    expect(findEntityView(transcript.result.current.entities, "job", "job_raw", SESSION_REF)).toMatchObject({
      stale: false,
      ended: true,
    }),
  );
  transcript.unmount();
  expect(sessionActivitySnapshot(client, SESSION_REF, "session")).toBeNull();
  expect(sessionActivitySnapshot(client, SESSION_REF, "subtree")).toBeNull();
  const calls = client.calls.length;
  act(() => client.emitNotification(activityChangedNotification({ ref: SESSION_REF, threadId: "owner" }, ["jobs"])));
  expect(client.calls).toHaveLength(calls);
});

test("exposes a rotating requestMoreDelegates callback per incomplete page and clears it when complete", async () => {
  const client = activityClient();
  const cursors: Array<string | undefined> = [];
  client.on("evener/thread/delegates/list", ({ ref, scope, cursor }) => {
    cursors.push(cursor);
    const context = activityContext(ref);
    if (!cursor) {
      return {
        context,
        scope: scope ?? "subtree",
        delegates: [activityDelegate({ delegateId: "dlg_newest", ownerRef: ref, rootRef: ref, childRef: "local:c1" })],
        page: { complete: false, nextCursor: "page-2", issues: [] },
      };
    }
    if (cursor === "page-2") {
      return {
        context,
        scope: scope ?? "subtree",
        delegates: [
          activityDelegate({
            delegateId: "dlg_older",
            ownerRef: ref,
            rootRef: ref,
            childRef: "local:c2",
            status: "completed",
            outcome: "done",
            terminal: true,
          }),
        ],
        page: { complete: false, nextCursor: "page-3", issues: [] },
      };
    }
    if (cursor === "page-3") {
      return {
        context,
        scope: scope ?? "subtree",
        delegates: [
          activityDelegate({
            delegateId: "dlg_page3",
            ownerRef: ref,
            rootRef: ref,
            childRef: "local:c4",
            status: "completed",
            outcome: "done",
            terminal: true,
          }),
        ],
        page: { complete: true, issues: [] },
      };
    }
    throw new Error(`unexpected cursor ${cursor}`);
  });
  connectionStore.getState().connect(client);

  const { result } = renderHook(() => useEntityView(SESSION_REF, thread([])));
  await waitFor(() => expect(result.current.requestMoreDelegates).toBeTypeOf("function"));
  expect(cursors).toEqual([undefined]);
  const page1Demand = result.current.requestMoreDelegates;

  act(() => page1Demand?.());
  await waitFor(() =>
    expect(findEntityView(result.current.entities, "delegate", "dlg_older", SESSION_REF)?.kind).toBe("delegate"),
  );
  await waitFor(() => expect(result.current.requestMoreDelegates).toBeTypeOf("function"));
  expect(result.current.requestMoreDelegates).not.toBe(page1Demand);
  expect(cursors).toEqual([undefined, "page-2"]);

  act(() => result.current.requestMoreDelegates?.());
  await waitFor(() =>
    expect(findEntityView(result.current.entities, "delegate", "dlg_page3", SESSION_REF)?.kind).toBe("delegate"),
  );
  expect(result.current.requestMoreDelegates).toBeUndefined();
  expect(cursors).toEqual([undefined, "page-2", "page-3"]);
});

test("clears requestMoreDelegates when a continuation fails", async () => {
  const client = activityClient();
  const cursors: Array<string | undefined> = [];
  client.on("evener/thread/delegates/list", ({ ref, scope, cursor }) => {
    cursors.push(cursor);
    if (!cursor) {
      return {
        context: activityContext(ref),
        scope: scope ?? "subtree",
        delegates: [activityDelegate({ delegateId: "dlg_newest", ownerRef: ref, rootRef: ref, childRef: "local:c1" })],
        page: { complete: false, nextCursor: "page-2", issues: [] },
      };
    }
    throw new Error("permanent failure");
  });
  connectionStore.getState().connect(client);
  const { result } = renderHook(() => useEntityView(SESSION_REF, thread([])));
  await waitFor(() => expect(result.current.requestMoreDelegates).toBeTypeOf("function"));
  act(() => result.current.requestMoreDelegates?.());
  await waitFor(() => expect(cursors).toEqual([undefined, "page-2"]));
  await waitFor(() => expect(sessionActivitySnapshot(client, SESSION_REF, "subtree")?.delegates.error).not.toBeNull());
  expect(result.current.requestMoreDelegates).toBeUndefined();
  expect(cursors).toEqual([undefined, "page-2"]);
});

test("adopts resolved activity context.ref as ownerRef only when context.sessionId matches the rendered thread", async () => {
  const workspaceRef = "local:ws_alias";
  const replacementRef = "local:sess_replacement";
  const client = activityClient();
  const context = {
    ...activityContext(replacementRef),
    sessionId: "sess_replacement",
    rootRef: replacementRef,
  };
  client.on("evener/thread/activity/read", ({ scope }) => ({ ...activitySummary(replacementRef, scope), context }));
  client.on("evener/thread/jobs/list", ({ scope }) => ({
    context,
    scope: scope ?? "session",
    jobs: [],
    page: { complete: true, issues: [] },
  }));
  client.on("evener/thread/delegates/list", ({ scope }) => ({
    context,
    scope: scope ?? "subtree",
    delegates: [
      activityDelegate({
        delegateId: "dlg_cleared",
        ownerRef: replacementRef,
        rootRef: replacementRef,
        childRef: "local:c_cleared",
        status: "completed",
        outcome: "done",
        terminal: true,
      }),
    ],
    page: { complete: true, issues: [] },
  }));
  connectionStore.getState().connect(client);

  // Stale thread sessionId does not adopt another session's resolved ref.
  const mismatched = renderHook(({ model }) => useEntityView(workspaceRef, model), {
    initialProps: {
      model: thread([turn([delegateLaunchItem("d1", "dlg_cleared", "local:c_cleared")])], {
        ref: workspaceRef,
        threadId: "sess_old",
        imageSessionId: "sess_old",
      }),
    },
  });
  await waitFor(() => expect(sessionActivitySnapshot(client, workspaceRef, "subtree")?.delegates.complete).toBe(true));
  expect(mismatched.result.current.ownerRef).toBe(workspaceRef);
  expect(findEntityView(mismatched.result.current.entities, "delegate", "dlg_cleared", workspaceRef)).toBeUndefined();

  // Once the rendered thread matches context.sessionId, ownerRef adopts context.ref.
  mismatched.rerender({
    model: thread([turn([delegateLaunchItem("d1", "dlg_cleared", "local:c_cleared")])], {
      ref: workspaceRef,
      threadId: "sess_replacement",
      imageSessionId: "sess_replacement",
    }),
  });
  expect(mismatched.result.current.ownerRef).toBe(replacementRef);
  expect(findEntityView(mismatched.result.current.entities, "delegate", "dlg_cleared", replacementRef)?.kind).toBe(
    "delegate",
  );
});

function delegateLaunchItem(id: string, delegateId: string, childRef: string): ItemModel {
  return {
    id,
    turnId: "turn-1",
    type: "commandExecution",
    toolName: "delegate",
    text: "",
    output: JSON.stringify({ delegate_id: delegateId, status: "running", transcript_ref: childRef }),
    status: "completed",
  };
}
