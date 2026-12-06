import type { NavigationProjectResource, NavigationSessionSummary } from "@evener/appwire-client";
import {
  createNavigationStore,
  keyID,
  type ResourceKey,
  type ResourceState,
} from "@evener/appwire-client/state/navigation";
import { memoryNavigationPersistence } from "@evener/appwire-client/testing/navigationPersistence";
import { afterEach, beforeEach, expect, test } from "vitest";
import { startNavigationArchiveSync } from "./navigationArchiveSync";
import { resetOutlineTranscriptSyncForTests, setTranscriptCachePortForTests } from "./outlineTranscriptSync";
import { MemoryTranscriptCachePort } from "./transcriptCachePort";

class ArchiveRecordingPort extends MemoryTranscriptCachePort {
  readonly calls: Array<{ refs: readonly string[]; archived: boolean }> = [];
  override async setSessionArchived(_hubScope: string, refs: readonly string[], archived: boolean): Promise<void> {
    this.calls.push({ refs, archived });
  }
}

function summary(ref: string, archived = false): NavigationSessionSummary {
  return {
    kind: "session",
    ref,
    host_id: "local",
    session_id: ref.replace(/^local:/, ""),
    title: ref,
    project: "p",
    state: "idle",
    archived,
    live: false,
    children: [],
  };
}

function resource<T>(key: ResourceKey, data: T): ResourceState<T> {
  return {
    key,
    data,
    loading: false,
    error: null,
    stale: false,
    loadedRevision: 1,
    targetRevision: 1,
    forceToken: 0,
    etag: "e",
    generationID: "g1",
  };
}

function projectResource(projectKey: string, recent: NavigationSessionSummary[], archived: NavigationSessionSummary[]) {
  const data: NavigationProjectResource = {
    key: projectKey,
    truncated: false,
    generation_id: "g1",
    revision: 1,
    current: { sessions: [], remaining: 0 },
    recent: { sessions: recent, remaining: 0 },
    archived: { sessions: archived, remaining: 0 },
  };
  return resource({ kind: "project", projectKey }, data);
}

beforeEach(() => {
  resetOutlineTranscriptSyncForTests();
});

afterEach(() => {
  resetOutlineTranscriptSyncForTests();
});

test("reconciles cached session archive flags when navigation reopens an archived project", () => {
  const port = new ArchiveRecordingPort();
  setTranscriptCachePortForTests(port);
  const store = createNavigationStore({ persistence: memoryNavigationPersistence() });
  const archivedCatalogKey: ResourceKey = { kind: "catalog", catalog: "archived_projects", offset: 0, limit: 100 };
  const projectsCatalogKey: ResourceKey = { kind: "catalog", catalog: "projects", offset: 0, limit: 100 };
  const projectKey: ResourceKey = { kind: "project", projectKey: "p" };

  // Initially project "p" is archived; its older cached session "local:s1" has never been opened.
  store.setState({
    resources: new Map([
      [
        keyID(archivedCatalogKey),
        resource(archivedCatalogKey, {
          generation_id: "g1",
          revision: 1,
          projects: [{ key: "p", name: "Proj", session_count: 1, is_archived: true }],
          remaining: 0,
        }),
      ],
      [
        keyID(projectsCatalogKey),
        resource(projectsCatalogKey, { generation_id: "g1", revision: 1, projects: [], remaining: 0 }),
      ],
    ]),
  });

  const stop = startNavigationArchiveSync(store);
  try {
    expect(port.calls).toEqual([]);

    // Starting a new session in "p" clears the project archive and moves "p" back to projects catalog.
    store.setState({
      resources: new Map([
        [
          keyID(archivedCatalogKey),
          resource(archivedCatalogKey, { generation_id: "g1", revision: 2, projects: [], remaining: 0 }),
        ],
        [
          keyID(projectsCatalogKey),
          resource(projectsCatalogKey, {
            generation_id: "g1",
            revision: 2,
            projects: [{ key: "p", name: "Proj", session_count: 2, is_archived: false }],
            remaining: 0,
          }),
        ],
      ]),
    });

    // Project resource loads on the next update with the unarchived older session "local:s1".
    store.setState((state) => ({
      resources: new Map([
        ...state.resources,
        [keyID(projectKey), projectResource("p", [summary("local:s2", false), summary("local:s1", false)], [])],
      ]),
    }));

    expect(port.calls).toContainEqual({ refs: ["local:s1", "s1"], archived: false });
    expect(port.calls).toContainEqual({ refs: ["local:s2", "s2"], archived: false });

    // Re-emitting the same unarchived state does not trigger redundant cache writes.
    const countBefore = port.calls.length;
    store.setState((state) => ({
      resources: new Map(state.resources),
    }));
    expect(port.calls).toHaveLength(countBefore);
  } finally {
    stop();
  }
});

test("reconciles cached session archive flags on initial load without prior archived catalog history", () => {
  const port = new ArchiveRecordingPort();
  setTranscriptCachePortForTests(port);
  const store = createNavigationStore({ persistence: memoryNavigationPersistence() });
  const projectsCatalogKey: ResourceKey = { kind: "catalog", catalog: "projects", offset: 0, limit: 100 };
  const projectKey: ResourceKey = { kind: "project", projectKey: "p" };

  // Project "p" was already reopened (e.g. via CLI) before this browser session opened.
  store.setState({
    resources: new Map([
      [
        keyID(projectsCatalogKey),
        resource(projectsCatalogKey, {
          generation_id: "g1",
          revision: 1,
          projects: [{ key: "p", name: "Proj", session_count: 2, is_archived: false }],
          remaining: 0,
        }),
      ],
    ]),
  });

  const stop = startNavigationArchiveSync(store);
  try {
    expect(port.calls).toEqual([]);

    // Expanding "p" loads an older unarchived session and a session that remains individually archived.
    store.setState((state) => ({
      resources: new Map([
        ...state.resources,
        [keyID(projectKey), projectResource("p", [summary("local:s1", false)], [summary("local:s3", true)])],
      ]),
    }));

    expect(port.calls).toContainEqual({ refs: ["local:s1", "s1"], archived: false });
    expect(port.calls).toContainEqual({ refs: ["local:s3", "s3"], archived: true });
  } finally {
    stop();
  }
});

test("reconciles cached archive flags for pinned sessions loaded through pin_section alone", () => {
  const port = new ArchiveRecordingPort();
  setTranscriptCachePortForTests(port);
  const store = createNavigationStore({ persistence: memoryNavigationPersistence() });
  const pinCatalogKey: ResourceKey = { kind: "pin_catalog", offset: 0, limit: 100 };
  const pinSectionKey: ResourceKey = { kind: "pin_section", sectionId: "pins", offset: 0, limit: 50 };

  store.setState({
    visibleResourceKeys: new Set([keyID(pinSectionKey)]),
    resources: new Map([
      [
        keyID(pinCatalogKey),
        resource(pinCatalogKey, {
          generation_id: "g1",
          revision: 1,
          pin_sections: [{ id: "pins", name: "Pins", count: 2 }],
          remaining: 0,
        }),
      ],
      [
        keyID(pinSectionKey),
        resource(pinSectionKey, {
          generation_id: "g1",
          revision: 1,
          sessions: [summary("local:pinned_unarchived", false), summary("local:pinned_archived", true)],
          remaining: 0,
        }),
      ],
    ]),
  });

  const stop = startNavigationArchiveSync(store);
  try {
    expect(port.calls).toContainEqual({
      refs: ["local:pinned_unarchived", "pinned_unarchived"],
      archived: false,
    });
    expect(port.calls).toContainEqual({
      refs: ["local:pinned_archived", "pinned_archived"],
      archived: true,
    });
  } finally {
    stop();
  }
});
