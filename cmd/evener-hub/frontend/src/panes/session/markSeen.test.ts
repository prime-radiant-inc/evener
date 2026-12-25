import { type NavigationSessionSummary, WireError } from "@evener/appwire-client";
import { keyID } from "@evener/appwire-client/state/navigation";
import { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { act, cleanup, renderHook, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, expect, test } from "vitest";
import { connectionStore, resetConnectionStoreForTests } from "../../stores/connection";
import { navigationStore, resetNavigationStoreForTests } from "../../stores/navigation/store";
import { sessionReadProgress } from "../../stores/readProgress";
import { threadsStore } from "../../stores/threads";
import { seenThroughToMark, seenThroughWithMotion, useMarkSessionSeenOnOpen } from "./markSeen";

const REF = "local:01SEEN";
const FIRST_TURN = "2026-09-26T11:58:00.123Z";
const NEXT_TURN = "2026-09-26T12:04:00.456Z";
const SEEN_SET = "evener/session/seen/set";

let visibility: DocumentVisibilityState = "visible";

// showRow installs the pane's row as a loaded navigation location, the way the
// hub's location read would.
function showRow(fields: Partial<NavigationSessionSummary>): void {
  const key = { kind: "location", ref: REF } as const;
  const data = {
    generation_id: "generation_test",
    revision: 1,
    ref: REF,
    top_level_ref: REF,
    top_level: true,
    session: {
      ref: REF,
      host_id: "local",
      session_id: "01SEEN",
      title: "Finished work",
      project: "test-project",
      state: "idle",
      kind: "session",
      live: true,
      children: [],
      ...fields,
    },
  };
  navigationStore.setState({
    mode: "v3",
    clientGenerationID: "generation_test",
    resources: new Map([
      [
        keyID(key),
        {
          key,
          data,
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

function connectFake(): FakeClient {
  const fake = new FakeClient("ready");
  fake.on(SEEN_SET, () => ({ ok: true, changed: true, navigation: { generation_id: "generation_test", targets: [] } }));
  connectionStore.getState().connect(fake);
  return fake;
}

const marks = (fake: FakeClient) => fake.calls.filter((call) => call.method === SEEN_SET).map((call) => call.params);
const markFor = (turn: string) => ({ sessions: [{ ref: REF, seenThrough: Date.parse(turn) }] });

function setVisibility(next: DocumentVisibilityState): void {
  visibility = next;
  act(() => {
    document.dispatchEvent(new Event("visibilitychange"));
  });
}

beforeEach(() => {
  resetConnectionStoreForTests();
  resetNavigationStoreForTests();
  sessionReadProgress.reset();
  localStorage.clear();
  visibility = "visible";
  Object.defineProperty(document, "visibilityState", { configurable: true, get: () => visibility });
});

afterEach(() => {
  cleanup();
  Reflect.deleteProperty(document, "visibilityState");
  resetConnectionStoreForTests();
  resetNavigationStoreForTests();
});

test("only an unseen row that carries its turn end has a turn to mark", () => {
  expect(seenThroughToMark({ unseen: true, turn_ended_at: FIRST_TURN })).toBe(Date.parse(FIRST_TURN));
  expect(seenThroughToMark({ unseen: false, turn_ended_at: FIRST_TURN })).toBeUndefined();
  expect(seenThroughToMark({ turn_ended_at: FIRST_TURN })).toBeUndefined();
  expect(seenThroughToMark({ unseen: true })).toBeUndefined();
  expect(seenThroughToMark({ unseen: true, turn_ended_at: "not a time" })).toBeUndefined();
  expect(seenThroughToMark(undefined)).toBeUndefined();
});

test("opening the pane marks the turn its row shows, once", () => {
  showRow({ unseen: true, turn_ended_at: FIRST_TURN });
  const fake = connectFake();
  renderHook(() => useMarkSessionSeenOnOpen(REF));
  expect(marks(fake)).toEqual([markFor(FIRST_TURN)]);
  // The hub's answer arrives as a navigation update and must not mark again.
  act(() => showRow({ turn_ended_at: FIRST_TURN }));
  expect(marks(fake)).toEqual([markFor(FIRST_TURN)]);
});

test("a row that loads after the pane opens is marked when it arrives, and a turn that ends while you watch is too", () => {
  const fake = connectFake();
  renderHook(() => useMarkSessionSeenOnOpen(REF));
  expect(marks(fake)).toEqual([]);
  act(() => showRow({ unseen: true, turn_ended_at: FIRST_TURN }));
  expect(marks(fake)).toEqual([markFor(FIRST_TURN)]);
  // A turn that ends while you watch is seen, as on the phone (useMarkSeenInFront).
  act(() => showRow({ unseen: true, turn_ended_at: NEXT_TURN }));
  expect(marks(fake)).toEqual([markFor(FIRST_TURN), markFor(NEXT_TURN)]);
  expect(sessionReadProgress.isSeen({ ref: REF, unseen: true, turn_ended_at: NEXT_TURN })).toBe(true);
  // One mark per turn end: the hub's answer is not marked again.
  act(() => showRow({ turn_ended_at: NEXT_TURN }));
  expect(marks(fake)).toEqual([markFor(FIRST_TURN), markFor(NEXT_TURN)]);
});

test("a seen row, or one without a turn end, sends nothing", () => {
  const fake = connectFake();
  showRow({ unseen: false, turn_ended_at: FIRST_TURN });
  renderHook(() => useMarkSessionSeenOnOpen(REF)).unmount();
  showRow({});
  renderHook(() => useMarkSessionSeenOnOpen(REF));
  expect(marks(fake)).toEqual([]);
});

test("coming back to the page marks the turn the row shows now", () => {
  showRow({ unseen: true, turn_ended_at: FIRST_TURN });
  const fake = connectFake();
  renderHook(() => useMarkSessionSeenOnOpen(REF));
  setVisibility("hidden");
  // A turn that ends while the page is hidden marks nothing until it is shown.
  act(() => showRow({ unseen: true, turn_ended_at: NEXT_TURN }));
  expect(marks(fake)).toEqual([markFor(FIRST_TURN)]);
  setVisibility("visible");
  expect(marks(fake)).toEqual([markFor(FIRST_TURN), markFor(NEXT_TURN)]);
});

test("a pane that opens while the page is hidden waits until the page is shown", () => {
  visibility = "hidden";
  showRow({ unseen: true, turn_ended_at: FIRST_TURN });
  const fake = connectFake();
  renderHook(() => useMarkSessionSeenOnOpen(REF));
  expect(marks(fake)).toEqual([]);
  setVisibility("visible");
  expect(marks(fake)).toEqual([markFor(FIRST_TURN)]);
});

test("the mark waits for a ready connection", () => {
  showRow({ unseen: true, turn_ended_at: FIRST_TURN });
  renderHook(() => useMarkSessionSeenOnOpen(REF));
  const fake = connectFake();
  expect(marks(fake)).toEqual([markFor(FIRST_TURN)]);
});

const ACTIVITY_READ = "evener/activity/read";
const SEEN_MARK = "2026-09-26T12:00:00.000Z";
const activityFor = (lastMovedAt?: number) => ({
  sessions: [
    {
      ref: REF,
      minutes: [0, 0, 0, 0, 0, 0, 0],
      runningSubagents: 0,
      ...(lastMovedAt === undefined ? {} : { lastMovedAt }),
    },
  ],
});
const settle = () => act(async () => {});

test("the mark covers the session's last motion when it came after the hub's seen mark", () => {
  const moved = Date.parse(SEEN_MARK) + 60_000;
  expect(seenThroughWithMotion({ seen_through: SEEN_MARK }, moved)).toBe(moved);
  expect(seenThroughWithMotion({ seen_through: SEEN_MARK }, Date.parse(SEEN_MARK))).toBeUndefined();
  expect(seenThroughWithMotion({ seen_through: SEEN_MARK, unseen: true, turn_ended_at: FIRST_TURN }, moved)).toBe(
    moved,
  );
  expect(
    seenThroughWithMotion({ seen_through: SEEN_MARK, unseen: true, turn_ended_at: NEXT_TURN }, Date.parse(FIRST_TURN)),
  ).toBe(Date.parse(NEXT_TURN));
  // Without the hub's seen mark, motion can't be compared.
  expect(seenThroughWithMotion({}, moved)).toBeUndefined();
});

test("opening a pane marks a session seen through output that streamed after its seen mark", async () => {
  const moved = Date.parse(SEEN_MARK) + 60_000;
  showRow({ seen_through: SEEN_MARK, turn_ended_at: FIRST_TURN, unseen: false });
  const fake = connectFake();
  fake.on(ACTIVITY_READ, () => activityFor(moved));
  renderHook(() => useMarkSessionSeenOnOpen(REF));
  await settle();
  expect(fake.calls.find((call) => call.method === ACTIVITY_READ)?.params).toEqual({ refs: [REF] });
  expect(marks(fake)).toEqual([{ sessions: [{ ref: REF, seenThrough: moved }] }]);
});

// Another device can mark the session unread at the very mark this pane sent;
// coming back sends it again, which clears the unread (the hub's mark is
// idempotent otherwise).
test("coming back to the page sends its mark again, clearing an unread set elsewhere", async () => {
  showRow({ seen_through: SEEN_MARK, unseen: true, turn_ended_at: FIRST_TURN });
  const fake = connectFake();
  fake.on(ACTIVITY_READ, () => activityFor());
  renderHook(() => useMarkSessionSeenOnOpen(REF));
  await settle();
  setVisibility("hidden");
  setVisibility("visible");
  await settle();
  expect(marks(fake)).toEqual([markFor(FIRST_TURN), markFor(FIRST_TURN)]);
});

test("a read it can't decode still marks the unseen turn", async () => {
  showRow({ seen_through: SEEN_MARK, unseen: true, turn_ended_at: FIRST_TURN });
  const fake = connectFake();
  fake.on(ACTIVITY_READ, () => ({ nope: true }) as never);
  renderHook(() => useMarkSessionSeenOnOpen(REF));
  await settle();
  expect(marks(fake)).toEqual([markFor(FIRST_TURN)]);
});

test("the mark reads this session's motion, not another's in the same answer", async () => {
  showRow({ seen_through: SEEN_MARK, unseen: false, turn_ended_at: FIRST_TURN });
  const fake = connectFake();
  fake.on(ACTIVITY_READ, () => ({
    sessions: [
      {
        ref: "local:other",
        minutes: [0, 0, 0, 0, 0, 0, 0],
        runningSubagents: 0,
        lastMovedAt: Date.parse(SEEN_MARK) + 60_000,
      },
      { ref: REF, minutes: [0, 0, 0, 0, 0, 0, 0], runningSubagents: 0, lastMovedAt: Date.parse(SEEN_MARK) - 1 },
    ],
  }));
  renderHook(() => useMarkSessionSeenOnOpen(REF));
  await settle();
  expect(marks(fake)).toEqual([]);
});

test("a pane closed while its read is out sends nothing", async () => {
  showRow({ seen_through: SEEN_MARK, unseen: true, turn_ended_at: FIRST_TURN });
  const fake = connectFake();
  let answer: (value: never) => void = () => {};
  fake.on(ACTIVITY_READ, () => new Promise<never>((resolve) => (answer = resolve)));
  const pane = renderHook(() => useMarkSessionSeenOnOpen(REF));
  await settle();
  pane.unmount();
  answer(activityFor(Date.parse(SEEN_MARK) + 60_000) as never);
  await settle();
  expect(marks(fake)).toEqual([]);
});

test("a failed activity read still marks the unseen turn", async () => {
  showRow({ seen_through: SEEN_MARK, unseen: true, turn_ended_at: FIRST_TURN });
  const failing = connectFake();
  failing.on(ACTIVITY_READ, () => {
    throw new Error("request timed out");
  });
  renderHook(() => useMarkSessionSeenOnOpen(REF));
  await settle();
  expect(marks(failing)).toEqual([markFor(FIRST_TURN)]);
});

test("a session with nothing new since its seen mark sends nothing", async () => {
  showRow({ seen_through: SEEN_MARK, unseen: false, turn_ended_at: FIRST_TURN });
  const quiet = connectFake();
  quiet.on(ACTIVITY_READ, () => activityFor(Date.parse(SEEN_MARK) - 1));
  renderHook(() => useMarkSessionSeenOnOpen(REF));
  await settle();
  expect(marks(quiet)).toEqual([]);
});

test("a page hidden while the read is out marks nothing until it is shown again", async () => {
  const moved = Date.parse(SEEN_MARK) + 60_000;
  showRow({ seen_through: SEEN_MARK, unseen: false, turn_ended_at: FIRST_TURN });
  const fake = connectFake();
  let answer: (value: never) => void = () => {};
  let reads = 0;
  fake.on(ACTIVITY_READ, () => {
    reads += 1;
    if (reads === 1) return new Promise<never>((resolve) => (answer = resolve));
    return activityFor(moved) as never;
  });
  renderHook(() => useMarkSessionSeenOnOpen(REF));
  await settle();
  setVisibility("hidden");
  answer(activityFor(moved) as never);
  await settle();
  expect(marks(fake)).toEqual([]);
  setVisibility("visible");
  await settle();
  expect(marks(fake)).toEqual([{ sessions: [{ ref: REF, seenThrough: moved }] }]);
});

test("a connection replaced while the read is out marks through the new one", async () => {
  const moved = Date.parse(SEEN_MARK) + 60_000;
  showRow({ seen_through: SEEN_MARK, unseen: false, turn_ended_at: FIRST_TURN });
  const first = connectFake();
  let answer: (value: never) => void = () => {};
  first.on(ACTIVITY_READ, () => new Promise<never>((resolve) => (answer = resolve)));
  renderHook(() => useMarkSessionSeenOnOpen(REF));
  await settle();
  const second = new FakeClient("ready");
  second.on(SEEN_SET, () => ({
    ok: true,
    changed: true,
    navigation: { generation_id: "generation_test", targets: [] },
  }));
  act(() => connectionStore.getState().connect(second));
  answer(activityFor(moved) as never);
  await settle();
  expect(marks(first)).toEqual([]);
  expect(marks(second)).toEqual([{ sessions: [{ ref: REF, seenThrough: moved }] }]);
});

test("a read that fails because its connection was replaced is read again through the new one", async () => {
  const moved = Date.parse(SEEN_MARK) + 60_000;
  showRow({ seen_through: SEEN_MARK, unseen: false, turn_ended_at: FIRST_TURN });
  const first = connectFake();
  let fail: (error: Error) => void = () => {};
  first.on(ACTIVITY_READ, () => new Promise<never>((_resolve, reject) => (fail = reject)));
  renderHook(() => useMarkSessionSeenOnOpen(REF));
  await settle();
  const second = new FakeClient("ready");
  second.on(SEEN_SET, () => ({
    ok: true,
    changed: true,
    navigation: { generation_id: "generation_test", targets: [] },
  }));
  second.on(ACTIVITY_READ, () => activityFor(moved));
  act(() => connectionStore.getState().connect(second));
  fail(new Error("connection closed"));
  await settle();
  expect(second.calls.filter((call) => call.method === ACTIVITY_READ)).toHaveLength(1);
  expect(marks(second)).toEqual([{ sessions: [{ ref: REF, seenThrough: moved }] }]);
});

// The hub only decides rows that carry a turn end. An older hub's rows (and a
// session that has not ended a turn yet) keep this browser's own read mark, so
// opening one still clears its unread marker and the mark survives a reload.
test("opening a row the hub cannot decide records this browser's read mark", async () => {
  sessionReadProgress.adoptEpoch([{ updated_at: "2026-09-25T09:00:00.000Z" }]);
  const updatedAt = "2026-09-26T11:58:00.123Z";
  const afterReload = { ref: REF, updated_at: updatedAt };
  expect(sessionReadProgress.isSeen(afterReload)).toBe(false);

  connectFake();
  showRow({ updated_at: updatedAt });
  renderHook(() => useMarkSessionSeenOnOpen(REF));
  await waitFor(() => expect(sessionReadProgress.isSeen(afterReload)).toBe(true));
});

// openWhileHubFails marks FIRST_TURN over a connection that is lost before the
// hub answers, then closes the pane: what is left is only the waiting mark.
async function openWhileHubFails(error: Error, fields: Partial<NavigationSessionSummary> = {}): Promise<FakeClient> {
  showRow({ unseen: true, turn_ended_at: FIRST_TURN, ...fields });
  const failing = connectFake();
  failing.on(SEEN_SET, () => Promise.reject(error));
  const pane = renderHook(() => useMarkSessionSeenOnOpen(REF));
  await settle();
  pane.unmount();
  expect(marks(failing)).toEqual([markFor(FIRST_TURN)]);
  return failing;
}

async function reconnect(client: FakeClient): Promise<void> {
  act(() => {
    client.emitStateChange("reconnecting");
    client.emitStateChange("ready");
  });
  await settle();
}

const rowIsSeen = (turn: string) => sessionReadProgress.isSeen({ ref: REF, unseen: true, turn_ended_at: turn });

test("a mark the hub never answered goes again on every reconnect until it lands, then no more", async () => {
  const client = await openWhileHubFails(new Error("connection closed"));
  expect(rowIsSeen(FIRST_TURN)).toBe(true);
  // An error of the hub's own says nothing about the mark either.
  client.on(SEEN_SET, () => Promise.reject(new WireError("store error", -32603)));
  await reconnect(client);
  expect(marks(client)).toHaveLength(2);

  const second = connectFake();
  await settle();
  expect(marks(second)).toEqual([markFor(FIRST_TURN)]);
  await reconnect(second);
  expect(marks(second)).toHaveLength(1);
});

test("a mark still unanswered when its connection is replaced goes over the new one, whatever the old one says", async () => {
  showRow({ unseen: true, turn_ended_at: FIRST_TURN });
  const first = connectFake();
  let refuse: (error: Error) => void = () => {};
  first.on(SEEN_SET, () => new Promise((_resolve, reject) => (refuse = reject)));
  renderHook(() => useMarkSessionSeenOnOpen(REF)).unmount();
  const second = new FakeClient("ready");
  second.on(SEEN_SET, () => new Promise(() => {}));
  act(() => connectionStore.getState().connect(second));
  expect(marks(second)).toEqual([markFor(FIRST_TURN)]);
  refuse(new WireError("refused", -32602));
  await settle();
  expect(rowIsSeen(FIRST_TURN)).toBe(true);
});

test("only the newest mark of a session waits, and an older read does not replace it", async () => {
  await openWhileHubFails(new Error("connection closed"));
  sessionReadProgress.markRead({ ref: REF, turn_ended_at: NEXT_TURN, unseen: true }, Date.parse(NEXT_TURN));
  sessionReadProgress.markRead({ ref: REF, turn_ended_at: FIRST_TURN, unseen: true }, Date.parse(FIRST_TURN));
  const next = connectFake();
  await settle();
  expect(marks(next)).toEqual([markFor(NEXT_TURN)]);
});

test.each([
  { name: "already seen through it", unseen: false },
  { name: "marked unread since", unseen: true },
])("a waiting mark is dropped when the hub reports the session $name", async ({ unseen }) => {
  await openWhileHubFails(new Error("connection closed"));
  act(() => showRow({ unseen, turn_ended_at: FIRST_TURN, seen_through: SEEN_MARK }));
  const next = connectFake();
  await settle();
  expect(marks(next)).toEqual([]);
  expect(rowIsSeen(FIRST_TURN)).toBe(false);
});

test("a waiting mark that was made to clear an unread goes again though the hub's time already covers it", async () => {
  showRow({ seen_through: SEEN_MARK, unseen: true, turn_ended_at: FIRST_TURN });
  const failing = connectFake();
  failing.on(ACTIVITY_READ, () => activityFor());
  failing.on(SEEN_SET, () => Promise.reject(new Error("connection closed")));
  renderHook(() => useMarkSessionSeenOnOpen(REF));
  await settle();
  const next = connectFake();
  await settle();
  expect(marks(next)).toEqual([markFor(FIRST_TURN)]);
});

test("a waiting mark is dropped when its session is deleted", async () => {
  await openWhileHubFails(new Error("connection closed"));
  threadsStore.setState({ deletedRefs: new Set([REF]) });
  const next = connectFake();
  await settle();
  threadsStore.setState({ deletedRefs: new Set() });
  await reconnect(next);
  expect(marks(next)).toEqual([]);
});

test.each([
  { name: "as invalid", code: -32602 },
  { name: "because it does not know the method", code: -32601 },
])("a mark the hub refuses $name is dropped, and the row shows the hub's state again", async ({ code }) => {
  const client = await openWhileHubFails(new WireError("refused", code));
  expect(rowIsSeen(FIRST_TURN)).toBe(false);
  await reconnect(client);
  expect(marks(client)).toHaveLength(1);
});
