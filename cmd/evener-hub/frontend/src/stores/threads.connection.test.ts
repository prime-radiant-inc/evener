import type { ConnectionState } from "@evener/appwire-client";
import { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { act, cleanup, renderHook } from "@testing-library/react";
import { IDBFactory, IDBKeyRange } from "fake-indexeddb";
import { afterEach, beforeEach, describe, expect, test, vi } from "vitest";
import { connectFakeClient } from "../testing/connectionTestUtils";
import { connectionStore, resetConnectionStoreForTests, useConnectionStore } from "./connection";
import { IndexedDBTranscriptCachePort } from "./indexedDBTranscriptCache";
import { setTranscriptCachePortForTests } from "./outlineTranscriptSync";
import { resetThreadsStoreForTests } from "./threads";

let cache: IndexedDBTranscriptCachePort;
beforeEach(() => {
  resetConnectionStoreForTests();
  resetThreadsStoreForTests();
  cache = new IndexedDBTranscriptCachePort({
    indexedDB: new IDBFactory(),
    keyRange: IDBKeyRange,
    databaseName: `ordinary-connection-${crypto.randomUUID()}`,
  });
  setTranscriptCachePortForTests(cache);
});
afterEach(() => {
  cleanup();
  resetThreadsStoreForTests();
  cache.close();
  vi.restoreAllMocks();
});

describe("useConnectionStore", () => {
  // Connect installs two connection listeners: the core's and the shared
  // thread-subscription registry's wired by threads.ts. Both must be detached
  // when the connection is replaced.
  class CountingClient extends FakeClient {
    readonly stateCallbacks: Array<(s: ConnectionState) => void> = [];
    readonly detached = new Set<(s: ConnectionState) => void>();
    override onStateChange(cb: (s: ConnectionState) => void): () => void {
      this.stateCallbacks.push(cb);
      const detach = super.onStateChange(cb);
      return () => {
        this.detached.add(cb);
        detach();
      };
    }
  }

  test("hook reflects store state and updates on change", () => {
    const fake = connectFakeClient("idle");
    const { result } = renderHook(() => useConnectionStore((s) => s.state));
    expect(result.current).toBe("idle");

    act(() => {
      fake.emitStateChange("ready");
    });
    expect(result.current).toBe("ready");
  });

  test("a client swap retires the outgoing client's thread-subscription registry", () => {
    const outgoing = new CountingClient("ready");
    connectionStore.getState().connect(outgoing);
    // Connect wired the core's listener and the registry's; both are live.
    expect(outgoing.stateCallbacks).toHaveLength(2);
    expect(outgoing.detached.size).toBe(0);

    connectionStore.getState().connect(new FakeClient("ready"));

    // retireThreadSubscriptions from threads.ts's teardown detaches the
    // registry's listener, not just the core's.
    expect(outgoing.detached.size).toBe(2);
  });
});
