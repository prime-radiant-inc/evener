import type { ItemModel, ThreadModel, TurnModel } from "@evener/appwire-client";
import { findEntityView } from "@evener/appwire-client";
import { activityChangedNotification } from "@evener/appwire-client/testing/notifications";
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

function delegateLaunchItem(id: string, delegateId: string, childRef: string, outlined = false): ItemModel {
  if (outlined) {
    return {
      id,
      turnId: "turn-1",
      type: "commandExecution",
      toolName: "delegate",
      text: "",
      bodyOmitted: true,
      outlineMeta: { delegate: { delegateId, transcriptRef: childRef, status: "completed" } },
      status: "completed",
    };
  }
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

function delegateNotificationItem(id: string, delegateId: string): ItemModel {
  return {
    id,
    turnId: "turn-1",
    type: "steering",
    steeringKind: "notification",
    text: `<delegate-notification delegate_id="${delegateId}" name="worker" kind="report">{"kind":"reported","message":"done","metadata":{"outcome":"done"}}</delegate-notification>`,
    status: "completed",
  };
}

test("advances delegate activity pages only when a displayed transcript delegate is missing and stops once resolved", async () => {
  const client = activityClient();
  const cursors: Array<string | undefined> = [];
  client.on("evener/thread/delegates/list", ({ ref, scope, cursor }) => {
    cursors.push(cursor);
    const context = activityContext(ref);
    if (!cursor) {
      return {
        context,
        scope: scope ?? "session",
        delegates: [activityDelegate({ delegateId: "dlg_newest", ownerRef: ref, rootRef: ref, childRef: "local:c1" })],
        page: { complete: false, nextCursor: "page-2", issues: [] },
      };
    }
    if (cursor === "page-2") {
      return {
        context,
        scope: scope ?? "session",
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
          activityDelegate({
            delegateId: "dlg_notified",
            ownerRef: ref,
            rootRef: ref,
            childRef: "local:c3",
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
        scope: scope ?? "session",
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
        page: { complete: false, nextCursor: "page-4", issues: [] },
      };
    }
    return {
      context,
      scope: scope ?? "session",
      delegates: [activityDelegate({ delegateId: "dlg_oldest", ownerRef: ref, rootRef: ref, childRef: "local:c5" })],
      page: { complete: true, issues: [] },
    };
  });
  connectionStore.getState().connect(client);

  // First, only a newest-page delegate is in the loaded transcript window: no
  // extra page should be requested while hasMore is true.
  const { result, rerender } = renderHook(({ model }) => useEntityView(SESSION_REF, model), {
    initialProps: { model: thread([turn([delegateLaunchItem("d1", "dlg_newest", "local:c1")])]) },
  });
  await waitFor(() =>
    expect(findEntityView(result.current.entities, "delegate", "dlg_newest", SESSION_REF)?.kind).toBe("delegate"),
  );
  expect(cursors).toEqual([undefined]);

  // Scrolling back loads older turns carrying an outlined delegate card and a
  // delegate notification from page 2: pagination advances to page 2 and stops
  // without requesting page 3.
  rerender({
    model: thread([
      turn([
        delegateLaunchItem("d2", "dlg_older", "local:c2", true),
        delegateNotificationItem("n3", "dlg_notified"),
        delegateLaunchItem("d1", "dlg_newest", "local:c1"),
      ]),
    ]),
  });
  await waitFor(() =>
    expect(findEntityView(result.current.entities, "delegate", "dlg_older", SESSION_REF)?.kind).toBe("delegate"),
  );
  expect(findEntityView(result.current.entities, "delegate", "dlg_notified", SESSION_REF)?.kind).toBe("delegate");
  expect(cursors).toEqual([undefined, "page-2"]);

  // Scrolling even further back advances across page 3 and stops before page 4.
  rerender({
    model: thread([
      turn([
        delegateLaunchItem("d4", "dlg_page3", "local:c4"),
        delegateLaunchItem("d2", "dlg_older", "local:c2", true),
        delegateLaunchItem("d1", "dlg_newest", "local:c1"),
      ]),
    ]),
  });
  await waitFor(() =>
    expect(findEntityView(result.current.entities, "delegate", "dlg_page3", SESSION_REF)?.kind).toBe("delegate"),
  );
  expect(cursors).toEqual([undefined, "page-2", "page-3"]);
});

test("stops advancing delegate pages when a continuation fails", async () => {
  const client = activityClient();
  const cursors: Array<string | undefined> = [];
  client.on("evener/thread/delegates/list", ({ ref, scope, cursor }) => {
    cursors.push(cursor);
    if (!cursor) {
      return {
        context: activityContext(ref),
        scope: scope ?? "session",
        delegates: [activityDelegate({ delegateId: "dlg_newest", ownerRef: ref, rootRef: ref, childRef: "local:c1" })],
        page: { complete: false, nextCursor: "page-2", issues: [] },
      };
    }
    throw new Error("permanent failure");
  });
  connectionStore.getState().connect(client);
  renderHook(() => useEntityView(SESSION_REF, thread([turn([delegateLaunchItem("d2", "dlg_older", "local:c2")])])));
  await waitFor(() => expect(cursors).toEqual([undefined, "page-2"]));
  await waitFor(() => expect(sessionActivitySnapshot(client, SESSION_REF, "subtree")?.delegates.error).not.toBeNull());
  expect(cursors).toEqual([undefined, "page-2"]);
});

const VALID_DELEGATE_ID = "dlg_02wMz5TxvEMoJEDTDGOTil";
const VALID_SHELL_JOB_ID = "job_02wMz5TxvEMoJEDTDGOTil_000000000123";

test.each<[string, ItemModel]>([
  [
    "hydrated job_status call",
    {
      id: "js-1",
      turnId: "turn-1",
      type: "commandExecution",
      toolName: "job_status",
      text: "",
      argumentsJSON: JSON.stringify({ target: VALID_DELEGATE_ID }),
      output: JSON.stringify({ id: VALID_DELEGATE_ID, type: "delegate", status: "completed" }),
      raw: { id: VALID_DELEGATE_ID, type: "delegate", status: "completed" },
      status: "completed",
    },
  ],
  [
    "outlined job_status call",
    {
      id: "js-outline",
      turnId: "turn-1",
      type: "commandExecution",
      toolName: "job_status",
      text: "",
      bodyOmitted: true,
      outlineMeta: { summaryTarget: VALID_DELEGATE_ID, jobSummary: `${VALID_DELEGATE_ID} · completed` },
      status: "completed",
    },
  ],
  [
    "job_stop call",
    {
      id: "jstop-1",
      turnId: "turn-1",
      type: "commandExecution",
      toolName: "job_stop",
      text: "",
      argumentsJSON: JSON.stringify({ target: VALID_DELEGATE_ID }),
      status: "completed",
    },
  ],
  [
    "job_list structured row",
    {
      id: "jlist-1",
      turnId: "turn-1",
      type: "commandExecution",
      toolName: "job_list",
      text: "",
      raw: { items: [{ id: VALID_DELEGATE_ID, type: "delegate", status: "completed" }], total: 1 },
      status: "completed",
    },
  ],
  ["agent message mentioning delegate id", prose(`See ${VALID_DELEGATE_ID} for the finished audit.`)],
])("advances delegate activity pages when %s references a delegate beyond page 1", async (_label, item) => {
  const client = activityClient();
  const cursors: Array<string | undefined> = [];
  client.on("evener/thread/delegates/list", ({ ref, scope, cursor }) => {
    cursors.push(cursor);
    const context = activityContext(ref);
    if (!cursor) {
      return {
        context,
        scope: scope ?? "session",
        delegates: [activityDelegate({ delegateId: "dlg_newest", ownerRef: ref, rootRef: ref, childRef: "local:c1" })],
        page: { complete: false, nextCursor: "page-2", issues: [] },
      };
    }
    return {
      context,
      scope: scope ?? "session",
      delegates: [
        activityDelegate({
          delegateId: VALID_DELEGATE_ID,
          ownerRef: ref,
          rootRef: ref,
          childRef: "local:c-older",
          status: "completed",
          outcome: "done",
          terminal: true,
        }),
      ],
      page: { complete: true, issues: [] },
    };
  });
  connectionStore.getState().connect(client);

  const { result } = renderHook(() => useEntityView(SESSION_REF, thread([turn([item])])));
  await waitFor(() =>
    expect(findEntityView(result.current.entities, "delegate", VALID_DELEGATE_ID, SESSION_REF)?.kind).toBe("delegate"),
  );
  expect(cursors).toEqual([undefined, "page-2"]);
});

test("shell job_status target does not advance delegate activity pages", async () => {
  const client = activityClient();
  const cursors: Array<string | undefined> = [];
  client.on("evener/thread/delegates/list", ({ ref, scope, cursor }) => {
    cursors.push(cursor);
    return {
      context: activityContext(ref),
      scope: scope ?? "session",
      delegates: [activityDelegate({ delegateId: "dlg_newest", ownerRef: ref, rootRef: ref, childRef: "local:c1" })],
      page: { complete: false, nextCursor: "page-2", issues: [] },
    };
  });
  connectionStore.getState().connect(client);

  const shellStatus: ItemModel = {
    id: "js-shell",
    turnId: "turn-1",
    type: "commandExecution",
    toolName: "job_status",
    text: "",
    argumentsJSON: JSON.stringify({ target: VALID_SHELL_JOB_ID }),
    output: JSON.stringify({ id: VALID_SHELL_JOB_ID, type: "shell", status: "completed" }),
    raw: { id: VALID_SHELL_JOB_ID, type: "shell", status: "completed" },
    status: "completed",
  };
  const { result } = renderHook(() => useEntityView(SESSION_REF, thread([turn([shellStatus])])));
  await waitFor(() =>
    expect(findEntityView(result.current.entities, "delegate", "dlg_newest", SESSION_REF)?.kind).toBe("delegate"),
  );
  expect(cursors).toEqual([undefined]);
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
