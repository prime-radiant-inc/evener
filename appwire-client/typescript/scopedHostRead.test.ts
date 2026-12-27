// @vitest-environment node

import { afterEach, describe, expect, test, vi } from "vitest";
import {
  createScopedHostReadStore,
  pluginComponentsResultOrMissing,
  pluginPreviewReadInputs,
  SCOPED_HOST_READ_DEBOUNCE_MS,
  type ScopedHostReadInputs,
} from "./scopedHostRead";
import { FakeClient } from "./testing/fakeClient";

const client = {};

function inputs(overrides: Partial<ScopedHostReadInputs<string>> = {}): ScopedHostReadInputs<string> {
  return { client, host: "local", cwd: "/a", inputKey: "k", enabled: true, read: async () => "answer", ...overrides };
}

async function settle() {
  await vi.advanceTimersByTimeAsync(SCOPED_HOST_READ_DEBOUNCE_MS);
}

afterEach(() => {
  vi.useRealTimers();
});

describe("scoped host read store", () => {
  test("reads once after the inputs settle and reports the answer", async () => {
    vi.useFakeTimers();
    const read = vi.fn(async () => "answer");
    const store = createScopedHostReadStore<string>();
    const stop = store.start(inputs({ read }));
    expect(store.view(inputs({ read }))).toEqual({ status: "loading" });
    expect(read).not.toHaveBeenCalled();
    await settle();
    expect(read).toHaveBeenCalledTimes(1);
    expect(store.view(inputs())).toEqual({ status: "ready", response: "answer" });
    stop();
  });

  test("cancelling before the debounce elapses never reads", async () => {
    vi.useFakeTimers();
    const read = vi.fn(async () => "answer");
    const store = createScopedHostReadStore<string>();
    store.start(inputs({ read }))();
    await settle();
    expect(read).not.toHaveBeenCalled();
  });

  test("keeps the previous response while the same scope refreshes, and drops it for another host", async () => {
    vi.useFakeTimers();
    const store = createScopedHostReadStore<string>();
    store.start(inputs());
    await settle();

    const refreshed = inputs({ inputKey: "k2" });
    expect(store.view(refreshed)).toEqual({ status: "loading", response: "answer" });
    expect(store.view(inputs({ host: "buildbox" }))).toEqual({ status: "loading" });
    expect(store.view(inputs({ client: {} }))).toEqual({ status: "loading" });
  });

  test("an error for the same inputs keeps the response beside it; a new key does not claim it", async () => {
    vi.useFakeTimers();
    const store = createScopedHostReadStore<string>();
    store.start(inputs());
    await settle();

    const failing = inputs({
      read: async () => {
        throw new Error("down");
      },
    });
    store.retry();
    store.start(failing);
    await settle();
    const state = store.view(failing);
    expect(state.status).toBe("error");
    expect(state.response).toBe("answer");

    const other = inputs({ inputKey: "other", read: failing.read });
    store.start(other);
    await settle();
    expect(store.view(other).response).toBeUndefined();
  });

  test("an answer to a cancelled read is dropped", async () => {
    vi.useFakeTimers();
    let resolve: (value: string) => void = () => {};
    const slow = inputs({ read: () => new Promise<string>((r) => (resolve = r)) });
    const store = createScopedHostReadStore<string>();
    const stop = store.start(slow);
    await settle();
    stop();
    resolve("late");
    await vi.advanceTimersByTimeAsync(0);
    expect(store.view(slow)).toEqual({ status: "loading" });
  });

  test("retry changes the request identity so the view reports loading until it is started again", async () => {
    vi.useFakeTimers();
    const store = createScopedHostReadStore<string>();
    store.start(inputs());
    await settle();
    store.retry();
    expect(store.view(inputs())).toEqual({ status: "loading", response: "answer" });
    store.start(inputs());
    await settle();
    expect(store.view(inputs())).toEqual({ status: "ready", response: "answer" });
  });

  test("a disabled read reports its disabled state and forgets the last response", async () => {
    vi.useFakeTimers();
    const store = createScopedHostReadStore<string>();
    store.start(inputs());
    await settle();
    const off = inputs({ enabled: false, disabledState: { status: "ready", response: "off" } });
    store.start(off);
    expect(store.view(off)).toEqual({ status: "ready", response: "off" });
    expect(store.view(inputs())).toEqual({ status: "loading" });
  });

  test("notifies subscribers when an answer arrives", async () => {
    vi.useFakeTimers();
    const store = createScopedHostReadStore<string>();
    const listener = vi.fn();
    store.subscribe(listener);
    store.start(inputs());
    listener.mockClear();
    await settle();
    expect(listener).toHaveBeenCalled();
  });

  test("coalesces an input change before the debounce elapses and reads once", async () => {
    vi.useFakeTimers();
    let resolve!: (value: string) => void;
    const read = vi.fn(() => new Promise<string>((done) => (resolve = done)));
    const store = createScopedHostReadStore<string>();
    store.start(inputs({ cwd: "/one", read }))();
    const second = inputs({ cwd: "/two", read });
    const stop = store.start(second);
    await settle();
    expect(read).toHaveBeenCalledTimes(1);
    expect(store.view(second)).toEqual({ status: "loading" });
    resolve("answer");
    await vi.advanceTimersByTimeAsync(0);
    expect(store.view(second)).toEqual({ status: "ready", response: "answer" });
    stop();
  });

  test("drops a late answer to a superseded request and reports the new answer", async () => {
    vi.useFakeTimers();
    let resolveFirst!: (value: string) => void;
    let resolveSecond!: (value: string) => void;
    const first = inputs({
      inputKey: "k1",
      read: () => new Promise<string>((done) => (resolveFirst = done)),
    });
    const second = inputs({
      inputKey: "k2",
      read: () => new Promise<string>((done) => (resolveSecond = done)),
    });
    const store = createScopedHostReadStore<string>();
    const stopFirst = store.start(first);
    await settle();
    stopFirst();
    const stopSecond = store.start(second);
    await settle();
    resolveFirst("stale");
    await vi.advanceTimersByTimeAsync(0);
    expect(store.view(second)).toEqual({ status: "loading" });
    resolveSecond("answer");
    await vi.advanceTimersByTimeAsync(0);
    expect(store.view(second)).toEqual({ status: "ready", response: "answer" });
    stopSecond();
  });

  test("replaces the kept response when a same-scope refresh answers", async () => {
    vi.useFakeTimers();
    const store = createScopedHostReadStore<string>();
    const first = inputs({ read: async () => "first" });
    store.start(first);
    await settle();
    expect(store.view(first)).toEqual({ status: "ready", response: "first" });
    const refreshed = inputs({ inputKey: "k2", read: async () => "second" });
    const stop = store.start(refreshed);
    expect(store.view(refreshed)).toEqual({ status: "loading", response: "first" });
    await settle();
    expect(store.view(refreshed)).toEqual({ status: "ready", response: "second" });
    stop();
  });

  test("a changed scope drops the previous response and reports the new request's error", async () => {
    vi.useFakeTimers();
    const store = createScopedHostReadStore<string>();
    const first = inputs({ read: async () => "first" });
    store.start(first);
    await settle();
    expect(store.view(first)).toEqual({ status: "ready", response: "first" });
    const changed = inputs({
      cwd: "/b",
      read: async () => {
        throw new Error("down");
      },
    });
    const stop = store.start(changed);
    expect(store.view(changed)).toEqual({ status: "loading" });
    await settle();
    expect(store.view(changed)).toEqual({ status: "error", message: "down" });
    stop();
  });

  test("reports a read error and retry recovers with a fresh answer", async () => {
    vi.useFakeTimers();
    const store = createScopedHostReadStore<string>();
    const failing = inputs({
      read: async () => {
        throw new Error("down");
      },
    });
    store.start(failing);
    await settle();
    expect(store.view(failing)).toEqual({ status: "error", message: "down" });
    store.retry();
    expect(store.view(failing)).toEqual({ status: "loading" });
    const recovering = inputs({ read: async () => "recovered" });
    const stop = store.start(recovering);
    await settle();
    expect(store.view(recovering)).toEqual({ status: "ready", response: "recovered" });
    stop();
  });
});

describe("pluginPreviewReadInputs", () => {
  test("asks the selected host for the preview and sends overrides only when there are some", async () => {
    const fake = new FakeClient("ready");
    fake.on("evener/plugin/preview", () => ({ plugins: [] }));
    await pluginPreviewReadInputs({ client: fake, cwd: "/a", launchOverrides: {}, pluginRevision: 0 }).read();
    await pluginPreviewReadInputs({
      client: fake,
      cwd: "/a",
      launchOverrides: { enabledPlugins: ["p"] },
      pluginRevision: 0,
    }).read();
    expect(fake.calls.map((call) => call.params)).toEqual([
      { cwd: "/a" },
      { cwd: "/a", launchOverrides: { enabledPlugins: ["p"] } },
    ]);
  });

  test("changes the input key when overrides or the plugin revision change", () => {
    const fake = new FakeClient("ready");
    const base = { client: fake, cwd: "/a", launchOverrides: {}, pluginRevision: 0 };
    expect(pluginPreviewReadInputs(base).inputKey).toBe("{}\u00000");
    expect(pluginPreviewReadInputs({ ...base, launchOverrides: { enabledPlugins: ["p"] } }).inputKey).toBe(
      '{"enabledPlugins":["p"]}\u00000',
    );
    expect(pluginPreviewReadInputs({ ...base, pluginRevision: 1 }).inputKey).toBe("{}\u00001");
  });
});

describe("pluginComponentsResultOrMissing", () => {
  test("passes a present result row through unchanged and turns an absent row into an error row", () => {
    const present = { plugin: "linter", marketplace: "acme", components: { skills: ["lint"] } };
    expect(pluginComponentsResultOrMissing(present)).toBe(present);
    const missing = pluginComponentsResultOrMissing(undefined);
    expect(missing.components).toBeUndefined();
    expect(missing.error).toEqual(expect.any(String));
  });
});
