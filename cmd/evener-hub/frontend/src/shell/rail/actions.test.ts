// @vitest-environment jsdom

import { type SessionDeleteResponse, WireError } from "@evener/appwire-client";
import { keyID } from "@evener/appwire-client/state/navigation";
import { currentRead } from "@evener/appwire-client/testing/currentTranscript";
import { deferred } from "@evener/appwire-client/testing/deferred";
import { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { capability, completeSession, manifest, wireSnapshot } from "@evener/appwire-client/testing/navigation";
import { IDBFactory, IDBKeyRange } from "fake-indexeddb";
import { afterEach, beforeEach, describe, expect, test, vi } from "vitest";
import { archivedListKey, archivedListStore, resetArchivedListStoreForTests } from "../../stores/archivedList";
import { setCacheChannelFactoryForTests } from "../../stores/cacheLifetime";
import { connectionStore, resetConnectionStoreForTests } from "../../stores/connection";
import { IndexedDBTranscriptCachePort } from "../../stores/indexedDBTranscriptCache";
import { navigationStore } from "../../stores/navigation/store";
import {
  setTranscriptCachePortForTests,
  settleOutlineWritesForTests,
  transcriptCacheHubScope,
} from "../../stores/outlineTranscriptSync";
import { holdNextTransaction } from "../../stores/testing/stalledIndexedDB";
import { resetThreadsStoreForTests, threadsStore } from "../../stores/threads";
import {
  assignSessionPin,
  deletePinSection,
  deleteProject,
  deleteSession,
  isPinSectionNotFound,
  projectOwnership,
  renamePinSection,
  setArchived,
  setFavorite,
  unpinSession,
} from "./actions";

beforeEach(() => {
  resetConnectionStoreForTests();
  resetThreadsStoreForTests();
  resetArchivedListStoreForTests();
});

afterEach(() => {
  resetThreadsStoreForTests();
  vi.restoreAllMocks();
  resetConnectionStoreForTests();
});

describe("named pin sections", () => {
  test("assigns by name through the typed method and returns the canonical assignment", async () => {
    const client = new FakeClient();
    const response = {
      ok: true as const,
      changed: true,
      assignment: {
        sessionRef: "local:s1",
        section: { id: "canonical", name: "Research", memberCount: 1 },
      },
      navigation: { generation_id: "generation-a", targets: [] },
    };
    client.on("evener/session-pin/assign", (params) => {
      expect(params).toEqual({ sessionRef: "local:s1", sectionName: "Research" });
      return response;
    });

    await expect(assignSessionPin(client, "local:s1", { section_name: "Research" })).resolves.toEqual(response);
  });

  test("assigns by section ID without changing the target shape", async () => {
    const client = new FakeClient();
    const response = {
      ok: true as const,
      changed: false,
      assignment: { sessionRef: "local:s1", section: { id: "s/1", name: "Client", memberCount: 1 } },
      navigation: { generation_id: "generation-a", targets: [] },
    };
    client.on("evener/session-pin/assign", (params) => {
      expect(params).toEqual({ sessionRef: "local:s1", sectionId: "s/1" });
      return response;
    });

    await expect(assignSessionPin(client, "local:s1", { section_id: "s/1" })).resolves.toEqual(response);
  });

  test("assignment failures preserve the resource-not-found discriminator", async () => {
    const client = new FakeClient();
    client.on("evener/session-pin/assign", () => {
      throw new WireError("pin section not found", -32602, { evenerErrorInfo: "resourceNotFound" });
    });

    const error = await assignSessionPin(client, "local:s1", { section_id: "deleted" }).catch(
      (cause: unknown) => cause,
    );

    expect((error as Error).message).toBe("pin section not found");
    expect(isPinSectionNotFound(error)).toBe(true);
    expect(isPinSectionNotFound(new WireError("bad name", -32602, { evenerErrorInfo: "invalidParams" }))).toBe(false);
  });

  test("unpins through the typed method and preserves the navigation receipt", async () => {
    const client = new FakeClient();
    const response = {
      ok: true as const,
      changed: true,
      assignment: { sessionRef: "local:s/1" },
      navigation: { generation_id: "generation-a", targets: [] },
    };
    client.on("evener/session-pin/unpin", (params) => {
      expect(params).toEqual({ sessionRef: "local:s/1" });
      return response;
    });

    await expect(unpinSession(client, "local:s/1")).resolves.toEqual(response);
  });

  test("renames through the typed method and returns the canonical summary", async () => {
    const client = new FakeClient();
    const section = { id: "section/one", name: "New name", memberCount: 3 };
    const navigation = { generation_id: "g", targets: [] };
    const response = { ok: true as const, changed: true, section, navigation };
    client.on("evener/pin-section/rename", (params) => {
      expect(params).toEqual({ sectionId: "section/one", name: "New name" });
      return response;
    });

    await expect(renamePinSection(client, "section/one", "New name")).resolves.toEqual(response);
  });

  test("deletes through the typed method and returns the durable member count", async () => {
    const client = new FakeClient();
    const response = {
      ok: true as const,
      changed: true,
      memberCount: 4,
      navigation: { generation_id: "generation-a", targets: [] },
    };
    client.on("evener/pin-section/delete", (params) => {
      expect(params).toEqual({ sectionId: "section/one" });
      return response;
    });

    await expect(deletePinSection(client, "section/one")).resolves.toEqual(response);
  });
});

describe("setFavorite", () => {
  test("uses the typed AppWire method and preserves navigation targets", async () => {
    const client = new FakeClient();
    const response = {
      ok: true as const,
      navigation: { generation_id: "generation-2", targets: [{ kind: "pin_catalog" as const, revision: 7 }] },
    };
    client.on("evener/favorite/set", (params) => {
      expect(params).toEqual({ kind: "project", id: "proj-key", favorited: false });
      return response;
    });

    await expect(
      setFavorite(client, "project", "proj-key", false, undefined, { favoritedBefore: true }),
    ).resolves.toEqual({
      ...response,
      failedSources: [],
      favorite: false,
    });
    expect(client.calls).toEqual([
      { method: "evener/favorite/set", params: { kind: "project", id: "proj-key", favorited: false } },
    ]);
  });

  test("propagates AppWire failures", async () => {
    const client = new FakeClient();
    client.on("evener/favorite/set", () => {
      throw new Error("favorite store error: boom");
    });
    await expect(setFavorite(client, "project", "x", true, undefined, { favoritedBefore: false })).rejects.toThrow(
      "favorite store error: boom",
    );
  });
});

describe("setArchived", () => {
  test("archive converges visible navigation when a hidden Live page fails", async () => {
    const client = new FakeClient("ready");
    let revision = 1;
    client.on("evener/archive/set", () => {
      revision = 2;
      return {
        ok: true,
        navigation: { generation_id: "generation_test", targets: [{ kind: "section", section: "live", revision }] },
      };
    });
    client.on("evener/navigation/read", (params) => {
      if (params.resource === "manifest") return wireSnapshot(params, manifest());
      if (params.resource === "section" && params.offset === 0)
        return wireSnapshot(
          params,
          { sessions: [completeSession({ ref: "live-001", live: true })], remaining: 5, truncated: true },
          `"visible-${revision}"`,
          revision,
        );
      if (params.resource === "section" && params.offset === 4) throw new Error("hidden page unavailable");
      throw new Error(`unexpected navigation read ${JSON.stringify(params)}`);
    });
    connectionStore.getState().connect(client);
    navigationStore.init(client, capability());
    const background = navigationStore.acquireBackgroundLivePages();
    try {
      await navigationStore.getState().loadSection("live", 0, 2);
      const hiddenPage = await background.load(4, 2);
      expect(hiddenPage.error).toBeInstanceOf(Error);

      const receipt = await setArchived("session", "live-001", true);
      await navigationStore.getState().applyNavigationMutation(receipt.navigation);

      expect(receipt.failedSources).toEqual([]);
      expect(
        navigationStore.getState().resources.get(keyID({ kind: "section", section: "live", offset: 0, limit: 2 }))
          ?.loadedRevision,
      ).toBe(2);
    } finally {
      background.release();
      navigationStore.reset();
      client.close();
    }
  });

  test("sends the typed AppWire request for a session and returns its receipt", async () => {
    const response = { ok: true, navigation: { generation_id: "g1", targets: [] } };
    const client = new FakeClient();
    client.on("evener/archive/set", (params) => {
      expect(params).toEqual({ kind: "session", id: "s1", archived: true });
      return response;
    });
    connectionStore.getState().connect(client);

    await expect(setArchived("session", "s1", true)).resolves.toEqual({ ...response, failedSources: [] });
    expect(client.calls).toEqual([
      { method: "evener/archive/set", params: { kind: "session", id: "s1", archived: true } },
    ]);
  });

  test("omits workingDir for a session", async () => {
    const client = new FakeClient();
    client.on("evener/archive/set", () => ({ ok: true, navigation: { generation_id: "g1", targets: [] } }));
    connectionStore.getState().connect(client);

    await setArchived("session", "local:abc", true);
    expect(client.calls[0]?.params).toEqual({ kind: "session", id: "local:abc", archived: true });
  });

  test("includes workingDir for a project", async () => {
    const client = new FakeClient();
    client.on("evener/archive/set", () => ({ ok: true, navigation: { generation_id: "g1", targets: [] } }));
    connectionStore.getState().connect(client);

    await setArchived("project", "proj-key", true, "/home/user/proj");
    expect(client.calls[0]?.params).toEqual({
      kind: "project",
      id: "proj-key",
      archived: true,
      workingDir: "/home/user/proj",
    });
  });

  test("propagates an AppWire failure", async () => {
    const client = new FakeClient();
    client.on("evener/archive/set", () => {
      throw new Error("archive store error: boom");
    });
    connectionStore.getState().connect(client);

    await expect(setArchived("session", "x", true)).rejects.toThrow("archive store error: boom");
  });
});

describe("deleteProject", () => {
  test("sends the typed AppWire request and returns its result", async () => {
    const response = {
      deleted: ["a", "b"],
      skipped: [],
      navigation: { generation_id: "g1", targets: [] },
    };
    const client = new FakeClient();
    client.on("evener/project/delete", () => response);
    connectionStore.getState().connect(client);

    await expect(deleteProject("proj-key", "/home/user/proj")).resolves.toEqual(response);
    expect(client.calls).toEqual([
      { method: "evener/project/delete", params: { key: "proj-key", workingDir: "/home/user/proj" } },
    ]);
  });

  test("propagates an AppWire conflict", async () => {
    const client = new FakeClient();
    client.on("evener/project/delete", () => {
      throw new Error("project has live sessions");
    });
    connectionStore.getState().connect(client);

    await expect(deleteProject("proj-key", "/dir")).rejects.toThrow("project has live sessions");
  });

  test("rejects when no AppWire client is connected", async () => {
    await expect(deleteProject("proj-key", "/dir")).rejects.toThrow("project delete action: no client connected");
  });
});

describe("deleteSession", () => {
  test("uses the typed AppWire method and returns its navigation receipt", async () => {
    const client = new FakeClient();
    const response = {
      deleted: ["abc"],
      skipped: [],
      navigation: { generation_id: "generation-3", targets: [] },
    };
    client.on("evener/session/delete", (params) => {
      expect(params).toEqual({ ref: "local:abc" });
      return response;
    });

    await expect(deleteSession(client, "local:abc")).resolves.toEqual(response);
    expect(client.calls).toEqual([{ method: "evener/session/delete", params: { ref: "local:abc" } }]);
  });

  test("sends the explicit tree-delete flag only after the tree confirmation", async () => {
    const client = new FakeClient();
    client.on("evener/session/delete", () => ({
      deleted: ["abc"],
      skipped: [],
      navigation: { generation_id: "generation-3", targets: [] },
    }));

    await deleteSession(client, "local:abc", { includeChildren: true });
    expect(client.calls).toEqual([
      { method: "evener/session/delete", params: { ref: "local:abc", includeChildren: true } },
    ]);
  });

  test("a refused delete (live or reserved target) resolves with the session in skipped, not an error", async () => {
    const client = new FakeClient();
    client.on("evener/session/delete", () => ({
      deleted: [],
      skipped: [{ id: "abc", reason: "resumed live" }],
      navigation: { generation_id: "generation-3", targets: [] },
    }));

    const result = await deleteSession(client, "local:abc");
    expect(result.skipped).toEqual([{ id: "abc", reason: "resumed live" }]);
  });

  test("propagates AppWire failures", async () => {
    const client = new FakeClient();
    client.on("evener/session/delete", () => {
      throw new Error("invalid session ID: boom");
    });

    await expect(deleteSession(client, "local:abc")).rejects.toThrow("invalid session ID: boom");
  });
});

describe("delete response fences", () => {
  test.each(["session", "project"])(
    "%s deletion blocks an in-flight hydrate while navigation is pending",
    async (kind) => {
      // Let the hub read start after the cache grace period, then hold both
      // completions until the deletion response has fenced the ref.
      vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
      const adapter = new IndexedDBTranscriptCachePort({
        indexedDB: new IDBFactory(),
        keyRange: IDBKeyRange,
        databaseName: `actions-${crypto.randomUUID()}`,
      });
      setTranscriptCachePortForTests(adapter);
      const lookup = holdNextTransaction(
        ["cacheState", "refGenerations", "sessionRefs", "sessionMeta", "outlineItems", "turns"],
        "readonly",
      );
      const postMessage = vi.fn();
      setCacheChannelFactoryForTests(
        () => Object.assign(new EventTarget(), { postMessage, close() {} }) as unknown as BroadcastChannel,
      );
      const client = new FakeClient();
      client.scriptHandshake({ features: { historyOutlineV1: true } } as never);
      const response: SessionDeleteResponse = {
        deleted: ["gone", "local:gone", "local:also-gone"],
        skipped: [{ id: "kept", reason: "busy" }],
        navigation: { generation_id: "g1", targets: [] },
      };
      const deletionResponse = deferred<SessionDeleteResponse>();
      client.on("evener/session/delete", () => deletionResponse.promise);
      client.on("evener/project/delete", () => deletionResponse.promise);
      const readStarted = deferred<void>();
      const finishRead = deferred<void>();
      client.on("thread/read", async (params) => {
        readStarted.resolve();
        await finishRead.promise;
        return { ...currentRead("local:gone"), requestGeneration: params.requestGeneration };
      });
      connectionStore.getState().connect(client);
      const hydration = threadsStore.getState().ensureThread("local:gone");
      const navigationStarted = deferred<void>();
      const navigation = deferred<void>();
      let navigationFinished = false;
      const caller = (async () => {
        const result = await (kind === "session" ? deleteSession(client, "local:gone") : deleteProject("p", "/w/p"));
        navigationStarted.resolve();
        await navigation.promise;
        navigationFinished = true;
        return result;
      })();
      try {
        await lookup.reached;
        await vi.advanceTimersByTimeAsync(50);
        await readStarted.promise;
        expect(threadsStore.getState().deletedRefs.size).toBe(0);
        expect(postMessage).not.toHaveBeenCalled();

        deletionResponse.resolve(response);
        await navigationStarted.promise;
        lookup.release();
        finishRead.resolve();
        await hydration;
        await settleOutlineWritesForTests();

        expect(navigationFinished).toBe(false);
        // The deletion fence admits no cached or read snapshot for the ref; the
        // owned ref keeps only its empty shell until the pane releases it.
        expect(threadsStore.getState().threads.get("local:gone")?.history).toBeUndefined();
        expect(client.calls.filter((call) => call.method === "thread/read")).toHaveLength(1);
        expect(await adapter.count(transcriptCacheHubScope())).toBe(0);
        expect([...threadsStore.getState().deletedRefs]).toEqual(["local:gone", "local:also-gone"]);
        expect(postMessage).toHaveBeenCalledExactlyOnceWith(
          expect.objectContaining({ kind: "deletion", refs: ["local:gone", "local:also-gone"] }),
        );

        navigation.resolve();
        await expect(caller).resolves.toEqual(response);
        expect(postMessage).toHaveBeenCalledTimes(1);
      } finally {
        deletionResponse.resolve(response);
        lookup.release();
        finishRead.resolve();
        navigation.resolve();
        await Promise.all([caller, hydration]);
        adapter.close();
        vi.useRealTimers();
      }
    },
  );
});

// A project decision is keyed by (source, project ID), so every project-level
// request the rail issues must name the source that owns the row: omitting it
// addresses this hub's own project with the same ID, and storing a favorite or
// archive under that key leaves the remote row unchanged.
describe("source-qualified project mutations", () => {
  test("classifies the owning sources a summary reports", () => {
    expect(projectOwnership(undefined)).toEqual({ local: true, hosts: [] });
    expect(projectOwnership([])).toEqual({ local: true, hosts: [] });
    expect(projectOwnership(["local"])).toEqual({ local: true, hosts: [] });
    expect(projectOwnership(["host-a"])).toEqual({ local: false, hosts: ["host-a"] });
    expect(projectOwnership(["local", "host-a"])).toEqual({ local: true, hosts: ["host-a"] });
    expect(projectOwnership(["host-a", "host-a"])).toEqual({ local: false, hosts: ["host-a"] });
  });

  test("a remote-only project favorite carries the owning source", async () => {
    const client = new FakeClient();
    const response = { ok: true as const, navigation: { generation_id: "g1", targets: [] } };
    client.on("evener/favorite/set", (params) => {
      expect(params).toEqual({ kind: "project", id: "p", favorited: true, source: "host-a" });
      return response;
    });

    await expect(setFavorite(client, "project", "p", true, ["host-a"], { favoritedBefore: false })).resolves.toEqual({
      ...response,
      failedSources: [],
      favorite: true,
    });
    expect(client.calls).toEqual([
      { method: "evener/favorite/set", params: { kind: "project", id: "p", favorited: true, source: "host-a" } },
    ]);
  });

  test("a merged project favorite addresses every owner, spelling the controller's own source as no field", async () => {
    const client = new FakeClient();
    client.on("evener/favorite/set", () => ({ ok: true, navigation: { generation_id: "g1", targets: [] } }));

    await setFavorite(client, "project", "p", false, ["local", "host-a"], { favoritedBefore: true });

    expect(client.calls.map((call) => call.params)).toEqual([
      { kind: "project", id: "p", favorited: false },
      { kind: "project", id: "p", favorited: false, source: "host-a" },
    ]);
  });

  test("a project summary with no reported sources keeps the controller-local request", async () => {
    const client = new FakeClient();
    client.on("evener/favorite/set", () => ({ ok: true, navigation: { generation_id: "g1", targets: [] } }));

    await setFavorite(client, "project", "p", true, undefined, { favoritedBefore: false });

    expect(client.calls).toEqual([
      { method: "evener/favorite/set", params: { kind: "project", id: "p", favorited: true } },
    ]);
  });

  // Round nine supersedes round eight's shape here: workingDir names a path on
  // the owner being asked, and a host's leg is validated against the path that
  // host reported for the ID (validateHostProjectArchive). Carrying the
  // controller's path to a host that uses a different one failed the remote leg
  // of every toggle, so only the local leg sends it.
  test("a remote-only project archive carries the owning source without a workingDir", async () => {
    const client = new FakeClient();
    client.on("evener/archive/set", () => ({ ok: true, navigation: { generation_id: "g1", targets: [] } }));
    connectionStore.getState().connect(client);

    await setArchived("project", "p", true, "/host-a/proj", ["host-a"]);

    expect(client.calls).toEqual([
      {
        method: "evener/archive/set",
        params: { kind: "project", id: "p", archived: true, source: "host-a" },
      },
    ]);
  });

  test("a merged project archive archives under every owning source", async () => {
    const client = new FakeClient();
    client.on("evener/archive/set", () => ({ ok: true, navigation: { generation_id: "g1", targets: [] } }));
    connectionStore.getState().connect(client);

    await setArchived("project", "p", true, undefined, ["local", "host-a"]);

    expect(client.calls.map((call) => call.params)).toEqual([
      { kind: "project", id: "p", archived: true },
      { kind: "project", id: "p", archived: true, source: "host-a" },
    ]);
  });

  test("session archive is keyed by the ref alone and never carries a source", async () => {
    const client = new FakeClient();
    client.on("evener/archive/set", () => ({ ok: true, navigation: { generation_id: "g1", targets: [] } }));
    connectionStore.getState().connect(client);

    await setArchived("session", "host-a:r1", true, undefined, ["host-a"]);

    expect(client.calls).toEqual([
      { method: "evener/archive/set", params: { kind: "session", id: "host-a:r1", archived: true } },
    ]);
  });

  test("deleteProject refuses a remote-only project without issuing a request", async () => {
    const client = new FakeClient();
    connectionStore.getState().connect(client);

    await expect(deleteProject("p", "/host-a/proj", ["host-a"])).rejects.toThrow(
      "project delete is local-only; this project also belongs to host-a",
    );
    expect(client.calls).toEqual([]);
  });

  test("deleteProject refuses a merged project instead of deleting this hub's own rows", async () => {
    const client = new FakeClient();
    connectionStore.getState().connect(client);

    await expect(deleteProject("p", "/shared/proj", ["local", "host-a", "host-b"])).rejects.toThrow(
      "project delete is local-only; this project also belongs to host-a, host-b",
    );
    expect(client.calls).toEqual([]);
  });

  test("deleteProject keeps the plain local request for a controller-only project", async () => {
    const response = { deleted: ["a"], skipped: [], navigation: { generation_id: "g1", targets: [] } };
    const client = new FakeClient();
    client.on("evener/project/delete", () => response);
    connectionStore.getState().connect(client);

    await expect(deleteProject("p", "/local/proj", ["local"])).resolves.toEqual(response);
    expect(client.calls).toEqual([
      { method: "evener/project/delete", params: { key: "p", workingDir: "/local/proj" } },
    ]);
  });
});

describe("coalesced project member mutations", () => {
  const response = { ok: true as const, navigation: { generation_id: "g1", targets: [] } };

  test("a coalesced project favorite addresses every member key under its own source", async () => {
    const client = new FakeClient();
    client.on("evener/favorite/set", () => response);

    const result = await setFavorite(
      client,
      "project",
      "synthetic-key",
      true,
      ["local", "host-a", "host-b"],
      { favoritedBefore: false },
      [
        { key: "local-project", source: "local" },
        { key: "host-a-project", source: "host-a" },
        { key: "host-b-project", source: "host-b" },
      ],
    );

    expect(result.favorite).toBe(true);
    expect(result.failedSources).toEqual([]);
    expect(client.calls.map((call) => call.params)).toEqual([
      { kind: "project", id: "local-project", favorited: true },
      { kind: "project", id: "host-a-project", favorited: true, source: "host-a" },
      { kind: "project", id: "host-b-project", favorited: true, source: "host-b" },
    ]);
  });

  test("a coalesced project archive uses member keys and sends the local working_dir only on the local member", async () => {
    const client = new FakeClient();
    client.on("evener/archive/set", () => response);
    connectionStore.getState().connect(client);

    await setArchived(
      "project",
      "synthetic-key",
      true,
      "/project/fallback",
      ["local", "host-a"],
      [
        { key: "local-project", source: "local", working_dir: "/local/repo" },
        { key: "host-a-project", source: "host-a", working_dir: "/host/a/repo" },
      ],
    );

    expect(client.calls.map((call) => call.params)).toEqual([
      { kind: "project", id: "local-project", archived: true, workingDir: "/local/repo" },
      { kind: "project", id: "host-a-project", archived: true, source: "host-a" },
    ]);
  });

  test("a coalesced project archive falls back to the project working_dir when the local member has none", async () => {
    const client = new FakeClient();
    client.on("evener/archive/set", () => response);
    connectionStore.getState().connect(client);

    await setArchived(
      "project",
      "synthetic-key",
      false,
      "/project/fallback",
      ["local", "host-a"],
      [
        { key: "local-project", source: "local" },
        { key: "host-a-project", source: "host-a", working_dir: "/host/a/repo" },
      ],
    );

    expect(client.calls.map((call) => call.params)).toEqual([
      { kind: "project", id: "local-project", archived: false, workingDir: "/project/fallback" },
      { kind: "project", id: "host-a-project", archived: false, source: "host-a" },
    ]);
  });

  test("a coalesced favorite clear that misses one member keeps the presented favorite", async () => {
    const client = new FakeClient();
    client.on("evener/favorite/set", (params) => {
      if (params.id === "host-a-project") throw new Error("host-a favorite store unreachable");
      return response;
    });

    const result = await setFavorite(
      client,
      "project",
      "synthetic-key",
      false,
      ["local", "host-a"],
      { favoritedBefore: true },
      [
        { key: "local-project", source: "local" },
        { key: "host-a-project", source: "host-a" },
      ],
    );

    expect(result.favorite).toBe(true);
    expect(result.failedSources).toEqual(["host-a"]);
    expect(client.calls.map((call) => call.params)).toEqual([
      { kind: "project", id: "local-project", favorited: false },
      { kind: "project", id: "host-a-project", favorited: false, source: "host-a" },
    ]);
  });

  test("failed member source names deduplicate in first-failure order", async () => {
    const client = new FakeClient();
    client.on("evener/favorite/set", (params) => {
      if (params.id === "local-project") return response;
      throw new Error("member favorite store unreachable");
    });

    const result = await setFavorite(
      client,
      "project",
      "synthetic-key",
      true,
      ["local", "host-a", "host-b"],
      { favoritedBefore: false },
      [
        { key: "local-project", source: "local" },
        { key: "host-a-first", source: "host-a" },
        { key: "host-b-first", source: "host-b" },
        { key: "host-a-second", source: "host-a" },
      ],
    );

    expect(result.favorite).toBe(true);
    expect(result.failedSources).toEqual(["host-a", "host-b"]);
    expect(client.calls).toHaveLength(4);
  });
});

// Every owner of a merged project has to be asked, and a rejection is not a
// reason to stop asking the rest: a resolved-looking remote owner that never
// received the request stays on its old decision, and the read side presents a
// favorite when any owner holds one. The fan-out therefore settles every owner
// and reports back what the settled set committed, so a partial result is
// surfaced instead of being confused with a clean failure.
describe("per-source fan-out settlement", () => {
  const receipt = { ok: true as const, navigation: { generation_id: "g1", targets: [] } };
  const failing = (unreachable: string) => (params: { source?: string }) => {
    if (params.source === unreachable) throw new Error(`${unreachable} favorite store unreachable`);
    return receipt;
  };

  test("a merged project fan-out carries the settling owners' value and the ones that failed", async () => {
    const client = new FakeClient();
    client.on("evener/favorite/set", failing("host-a"));

    const result = await setFavorite(client, "project", "p", true, ["local", "host-a"], { favoritedBefore: false });

    expect(result.favorite).toBe(true);
    expect(result.failedSources).toEqual(["host-a"]);
    expect(result.navigation).toEqual(receipt.navigation);
    expect(client.calls.map((call) => call.params)).toEqual([
      { kind: "project", id: "p", favorited: true },
      { kind: "project", id: "p", favorited: true, source: "host-a" },
    ]);
  });

  test("a failing controller request does not stop the remote owner from being asked", async () => {
    const client = new FakeClient();
    client.on("evener/favorite/set", (params) => {
      if (params.source === undefined) throw new Error("favorite store error: boom");
      return receipt;
    });

    const result = await setFavorite(client, "project", "p", true, ["local", "host-a"], { favoritedBefore: false });

    expect(client.calls.map((call) => call.params)).toEqual([
      { kind: "project", id: "p", favorited: true },
      { kind: "project", id: "p", favorited: true, source: "host-a" },
    ]);
    expect(result.failedSources).toEqual(["local"]);
    expect(result.favorite).toBe(true);
  });

  test("a clear that could not reach an owner keeps the value the read side may still present", async () => {
    const client = new FakeClient();
    client.on("evener/favorite/set", failing("host-a"));

    const result = await setFavorite(client, "project", "p", false, ["local", "host-a"], { favoritedBefore: true });

    expect(result.favorite).toBe(true);
    expect(result.failedSources).toEqual(["host-a"]);
  });

  test("a fan-out every owner rejected names each owner and rejects", async () => {
    const client = new FakeClient();
    client.on("evener/favorite/set", () => {
      throw new Error("favorite store error: boom");
    });

    const error = await setFavorite(client, "project", "p", true, ["local", "host-a"], {
      favoritedBefore: false,
    }).catch((cause: unknown) => cause);

    expect((error as Error).message).toContain("favorite store error: boom");
    expect((error as Error).message).toContain("local, host-a");
    expect(client.calls).toHaveLength(2);
  });

  test("an all-answering fan-out reports no failed owner and the requested value", async () => {
    const client = new FakeClient();
    client.on("evener/favorite/set", () => receipt);

    const result = await setFavorite(client, "project", "p", false, ["local", "host-a"], { favoritedBefore: true });

    expect(result.failedSources).toEqual([]);
    expect(result.favorite).toBe(false);
  });

  test("a partial project archive fan-out reports the owner that failed and keeps the receipt", async () => {
    const client = new FakeClient();
    client.on("evener/archive/set", (params) => {
      if (params.source === "host-a") throw new Error("host-a archive store unreachable");
      return receipt;
    });
    connectionStore.getState().connect(client);

    const result = await setArchived("project", "p", true, "/shared/proj", ["local", "host-a"]);

    expect(result.failedSources).toEqual(["host-a"]);
    expect(result.navigation).toEqual(receipt.navigation);
    // workingDir names a path on the owner being asked: the controller
    // resolves its own project from it and a host's leg is validated against
    // the path that host reported for the ID, so it rides the local leg only.
    expect(client.calls.map((call) => call.params)).toEqual([
      { kind: "project", id: "p", archived: true, workingDir: "/shared/proj" },
      { kind: "project", id: "p", archived: true, source: "host-a" },
    ]);
  });

  // Round nine: a failed leg is not a held favorite. The project the caller saw
  // unfavorited has no owner holding one, so the owner that could not be
  // reached was already on the value being requested — presenting it as
  // favorited would flip the row from an unreachable leg alone.
  test("clearing an unfavorited project with an unreachable owner stays unfavorited", async () => {
    const client = new FakeClient();
    client.on("evener/favorite/set", failing("host-a"));

    const result = await setFavorite(client, "project", "p", false, ["local", "host-a"], { favoritedBefore: false });

    expect(result.favorite).toBe(false);
    expect(result.failedSources).toEqual(["host-a"]);
    expect(result.navigation).toEqual(receipt.navigation);
  });

  test("a partial project favorite set is presented from the owner that committed it", async () => {
    const client = new FakeClient();
    client.on("evener/favorite/set", (params) => {
      if (params.source === undefined) throw new Error("local favorite store unreachable");
      return receipt;
    });

    const result = await setFavorite(client, "project", "p", true, ["local", "host-a"], { favoritedBefore: false });

    expect(result.favorite).toBe(true);
    expect(result.failedSources).toEqual(["local"]);
  });
});

describe("actions refresh the loaded archived lists", () => {
  beforeEach(() => resetArchivedListStoreForTests());

  const navigation = { generation_id: "g", targets: [] };
  const cases: Array<[string, (client: FakeClient) => Promise<unknown>]> = [
    ["archive", () => setArchived("session", "s1", false)],
    ["pin", (client) => assignSessionPin(client, "local:s1", { section_id: "notes" })],
    ["unpin", (client) => unpinSession(client, "local:s1")],
    ["delete session", (client) => deleteSession(client, "local:s1")],
    ["delete project", () => deleteProject("p", "/w/p")],
  ];
  test.each(cases)("%s refetches a loaded archived list", async (_name, act) => {
    const client = new FakeClient("ready");
    let listReads = 0;
    client.on("evener/archived/list", () => {
      listReads++;
      return { sessions: [], total: 0 };
    });
    client.on("evener/archive/set", () => ({ ok: true, navigation }));
    client.on("evener/session-pin/assign", () => ({
      ok: true,
      changed: true,
      assignment: { sessionRef: "local:s1", section: { id: "notes", name: "Notes", memberCount: 1 } },
      navigation,
    }));
    client.on("evener/session-pin/unpin", () => ({
      ok: true,
      changed: true,
      assignment: { sessionRef: "local:s1" },
      navigation,
    }));
    client.on("evener/session/delete", () => ({ deleted: ["s1"], skipped: [], navigation }));
    client.on("evener/project/delete", () => ({ deleted: [], skipped: [], navigation }));
    connectionStore.getState().connect(client);
    archivedListStore.setState({
      lists: { [archivedListKey("projects", "p")]: { rows: [], total: 0, loaded: true, loading: false, error: null } },
    });

    await act(client);

    await expect.poll(() => listReads).toBe(1);
  });
});
