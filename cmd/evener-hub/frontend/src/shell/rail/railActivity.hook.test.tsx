import { type ActivityReadResponse, WireError } from "@evener/appwire-client";
import { type Deferred, deferred } from "@evener/appwire-client/testing/deferred";
import { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { act, cleanup, render, renderHook, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, expect, test, vi } from "vitest";
import { connectionStore, resetConnectionStoreForTests } from "../../stores/connection";
import { RAIL_ACTIVITY_POLL_MS, useSessionActivityRead } from "./railActivity";

const ACTIVITY = {
  ref: "local:a",
  minutes: [0, 0, 0, 0, 0, 0, 0],
  runningSubagents: 0,
  latestIntent: "Reading the row tests.",
};

function readyWith(client: FakeClient): void {
  connectionStore.setState({ state: "ready", client });
}

beforeEach(() => {
  resetConnectionStoreForTests();
});

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  vi.useRealTimers();
  resetConnectionStoreForTests();
});

function wireBatches() {
  const client = new FakeClient();
  const batches: (Deferred<ActivityReadResponse> & { refs: string[] })[] = [];
  client.on("evener/activity/read", ({ refs }) => {
    const batch = { ...deferred<ActivityReadResponse>(), refs: refs ?? [] };
    batches.push(batch);
    return batch.promise;
  });
  return { client, batches };
}

function advance(ms = 0) {
  return act(async () => {
    await vi.advanceTimersByTimeAsync(ms);
  });
}

function Probe({ session }: { session: string }) {
  const read = useSessionActivityRead(session, true);
  return <output data-count={read?.activity.runningSubagents} />;
}

function rows(refs: string[], card?: string) {
  return (
    <>
      {refs.map((ref) => (
        <Probe key={ref} session={ref} />
      ))}
      {card && <Probe session={card} />}
    </>
  );
}

test("working rows share a sample", async () => {
  vi.useFakeTimers();
  const { client, batches } = wireBatches();
  readyWith(client);
  const refs = Array.from({ length: 20 }, (_, i) => `local:${i}`);
  const view = render(rows(refs, refs[0]));
  await advance();
  expect(batches).toHaveLength(1);
  expect(batches[0]!.refs).toHaveLength(20);
  expect(new Set(batches[0]!.refs)).toEqual(new Set(refs));
  const sessions = refs.map((ref, i) => ({ ...ACTIVITY, ref, runningSubagents: i }));
  await act(async () => batches[0]!.resolve({ sessions: [...sessions].reverse() }));
  const counts = () => Array.from(view.container.querySelectorAll("output"), (row) => row.dataset.count);
  expect(counts()).toEqual([...sessions, sessions[0]!].map((s) => String(s.runningSubagents)));
  view.rerender(rows(refs, refs[1]));
  await advance();
  expect(counts().at(-1)).toBe("1");
  expect(batches).toHaveLength(1);

  await advance(RAIL_ACTIVITY_POLL_MS);
  expect(batches).toHaveLength(2);
  expect(new Set(batches[1]!.refs)).toEqual(new Set(refs));
  await act(async () => batches[1]!.resolve({ sessions: [sessions[0]!] }));
  expect(counts()).toEqual(["0", ...Array(20).fill(undefined)]);
  view.rerender(rows(["local:new"]));
  view.unmount();
  await advance(3 * RAIL_ACTIVITY_POLL_MS);
  expect(batches).toHaveLength(2);
});

test("large samples use nonempty filters of at most 500 refs", async () => {
  vi.useFakeTimers();
  const { client, batches } = wireBatches();
  readyWith(client);
  const refs = Array.from({ length: 501 }, (_, i) => `local:${i}`);
  render(rows(refs));
  await advance();
  expect(batches.map((batch) => batch.refs.length)).toEqual([500, 1]);
  expect(new Set(batches.flatMap((batch) => batch.refs))).toEqual(new Set(refs));
});

test("a retired ref cannot reuse its outstanding batch when another row stays mounted", async () => {
  vi.useFakeTimers();
  const { client, batches } = wireBatches();
  readyWith(client);
  const refs = [ACTIVITY.ref, "local:b"];
  const view = render(rows(refs));
  await advance();
  view.rerender(rows([ACTIVITY.ref]));
  view.rerender(rows(refs));
  await advance();
  expect(batches.map((batch) => batch.refs)).toEqual([refs, ["local:b"]]);
  await act(async () => batches[0]!.resolve({ sessions: refs.map((ref) => ({ ...ACTIVITY, ref })) }));
  expect(Array.from(view.container.querySelectorAll("output"), (row) => row.dataset.count)).toEqual(["0", undefined]);
});

test("source-qualified rows settle independently even when a remote fails", async () => {
  vi.useFakeTimers();
  const { client, batches } = wireBatches();
  readyWith(client);
  const refs = ["local:a", "remote:a", "other:a"];
  const view = render(rows(refs));
  await advance();
  expect(batches.map((batch) => batch.refs).sort()).toEqual(refs.map((ref) => [ref]).sort());
  const batchFor = (ref: string) => batches.find((batch) => batch.refs.includes(ref))!;
  await act(async () => {
    batchFor("local:a").resolve({ sessions: [ACTIVITY] });
    batchFor("remote:a").reject(new Error("offline"));
  });
  expect(Array.from(view.container.querySelectorAll("output"), (row) => row.dataset.count)).toEqual([
    "0",
    undefined,
    undefined,
  ]);
  await advance(RAIL_ACTIVITY_POLL_MS);
  expect(
    batches
      .slice(3)
      .map((batch) => batch.refs)
      .sort(),
  ).toEqual([["local:a"], ["remote:a"]]);
  await act(async () => batchFor("other:a").resolve({ sessions: [{ ...ACTIVITY, runningSubagents: 9 }] }));
  expect(Array.from(view.container.querySelectorAll("output"), (row) => row.dataset.count)).toEqual([
    "0",
    undefined,
    undefined,
  ]);
});

test("a hung refresh cannot keep an old sample on screen or start overlapping reads", async () => {
  vi.useFakeTimers();
  const { client, batches } = wireBatches();
  readyWith(client);
  const { result } = renderHook(() => useSessionActivityRead(ACTIVITY.ref, true));
  await advance(250);
  await act(async () => batches[0]!.resolve({ sessions: [ACTIVITY] }));
  await advance(2 * RAIL_ACTIVITY_POLL_MS - 1);
  expect(result.current?.activity.ref).toBe(ACTIVITY.ref);
  await advance(1);
  expect(result.current).toBeNull();
  expect(batches).toHaveLength(2);
  await act(async () => batches[1]!.resolve({ sessions: [ACTIVITY] }));
  expect(result.current?.activity.ref).toBe(ACTIVITY.ref);
});

test("hidden and retired working stretches cannot supply a later visible read", async () => {
  vi.useFakeTimers();
  const { client, batches } = wireBatches();
  readyWith(client);
  const visibility = vi.spyOn(document, "visibilityState", "get");
  const show = (state: DocumentVisibilityState) =>
    act(() => {
      visibility.mockReturnValue(state);
      document.dispatchEvent(new Event("visibilitychange"));
    });
  const { result, rerender } = renderHook(({ active }) => useSessionActivityRead(ACTIVITY.ref, active), {
    initialProps: { active: true },
  });
  await advance();
  show("hidden");
  await act(async () => batches[0]!.resolve({ sessions: [ACTIVITY] }));
  expect(result.current).toBeNull();
  await advance(3 * RAIL_ACTIVITY_POLL_MS);
  expect(batches).toHaveLength(1);
  show("visible");
  await advance();
  expect(batches).toHaveLength(2);
  rerender({ active: false });
  await advance(3 * RAIL_ACTIVITY_POLL_MS);
  expect(batches).toHaveLength(2);
  rerender({ active: true });
  await advance();
  await act(async () => batches[1]!.resolve({ sessions: [ACTIVITY] }));
  expect(result.current).toBeNull();
  await act(async () => batches[2]!.resolve({ sessions: [ACTIVITY] }));
  expect(result.current?.activity.ref).toBe(ACTIVITY.ref);
});

test("reconnects and ready-client swaps take fresh samples and reject retired replies", async () => {
  vi.useFakeTimers();
  const first = wireBatches();
  const next = wireBatches();
  readyWith(first.client);
  const { result } = renderHook(() => useSessionActivityRead(ACTIVITY.ref, true));
  await advance();
  act(() => {
    connectionStore.setState({ state: "reconnecting" });
    readyWith(first.client);
  });
  await advance();
  expect(first.batches).toHaveLength(2);
  await act(async () => first.batches[0]!.resolve({ sessions: [ACTIVITY] }));
  expect(result.current).toBeNull();
  act(() => readyWith(next.client));
  await advance();
  await act(async () => first.batches[1]!.resolve({ sessions: [ACTIVITY] }));
  expect(result.current).toBeNull();
  await act(async () => next.batches[0]!.resolve({ sessions: [ACTIVITY] }));
  expect(result.current?.activity.ref).toBe(ACTIVITY.ref);
});

test("a working session reads the hub's pulse", async () => {
  const client = new FakeClient();
  client.on("evener/activity/read", () => ({ sessions: [ACTIVITY] }));
  readyWith(client);

  const { result } = renderHook(() => useSessionActivityRead("local:a", true));

  await waitFor(() => expect(result.current?.activity.latestIntent).toBe(ACTIVITY.latestIntent));
});

test("the read is dropped when the connection leaves ready", async () => {
  const client = new FakeClient();
  client.on("evener/activity/read", () => ({ sessions: [ACTIVITY] }));
  readyWith(client);

  const { result } = renderHook(() => useSessionActivityRead("local:a", true));
  await waitFor(() => expect(result.current).not.toBeNull());

  await act(async () => {
    connectionStore.setState({ state: "reconnecting", client: null });
  });
  expect(result.current).toBeNull();
});

test("the read is dropped when the session stops working", async () => {
  const client = new FakeClient();
  client.on("evener/activity/read", () => ({ sessions: [ACTIVITY] }));
  readyWith(client);

  const { result, rerender } = renderHook(
    ({ active }: { active: boolean }) => useSessionActivityRead("local:a", active),
    {
      initialProps: { active: true },
    },
  );
  await waitFor(() => expect(result.current).not.toBeNull());

  rerender({ active: false });
  expect(result.current).toBeNull();

  // The old read is gone, not merely hidden: a new working stretch must ask
  // the hub again rather than briefly re-serving the previous turn's read.
  rerender({ active: true });
  expect(result.current).toBeNull();
  await waitFor(() => expect(result.current).not.toBeNull());
});

test("a hub without the method stops polling for good", async () => {
  vi.useFakeTimers();
  const client = new FakeClient();
  let calls = 0;
  client.on("evener/activity/read", () => {
    calls++;
    throw new WireError("method not found", -32601);
  });
  readyWith(client);

  renderHook(() => useSessionActivityRead("local:a", true));
  await act(async () => {
    await vi.advanceTimersByTimeAsync(0);
  });
  expect(calls).toBe(1);

  await act(async () => {
    await vi.advanceTimersByTimeAsync(RAIL_ACTIVITY_POLL_MS * 3);
  });
  expect(calls).toBe(1);
  const visibility = vi.spyOn(document, "visibilityState", "get");
  for (const state of ["hidden", "visible"] as const) {
    visibility.mockReturnValue(state);
    act(() => document.dispatchEvent(new Event("visibilitychange")));
  }
  await advance();
  expect(calls).toBe(1);
});

test.each([false, true])("unsupported activity after the last row resumes (reconnected: %s)", async (reconnected) => {
  vi.useFakeTimers();
  const { client, batches } = wireBatches();
  readyWith(client);
  const { result, rerender } = renderHook(({ active }) => useSessionActivityRead(ACTIVITY.ref, active), {
    initialProps: { active: true },
  });
  await advance();
  await act(async () => batches[0]!.reject(new WireError("method not found", -32601)));
  rerender({ active: false });
  if (reconnected) {
    connectionStore.setState({ state: "reconnecting" });
    readyWith(client);
  }
  await advance(RAIL_ACTIVITY_POLL_MS);
  expect(vi.getTimerCount()).toBe(0);
  expect(batches).toHaveLength(1);

  rerender({ active: true });
  await advance(RAIL_ACTIVITY_POLL_MS);
  if (reconnected) {
    expect(batches).toHaveLength(2);
    await act(async () => batches[1]!.resolve({ sessions: [ACTIVITY] }));
    expect(result.current?.activity.ref).toBe(ACTIVITY.ref);
  } else {
    expect(batches).toHaveLength(1);
    expect(result.current).toBeNull();
  }
});
