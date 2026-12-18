import type {
  NavigationProjectResource,
  NavigationSessionLocation,
  NavigationSessionSummary,
} from "@evener/appwire-client";
import {
  createNavigationStore,
  keyID,
  navigationRootContainerKey,
  navigationViewScope,
  normalizedGraphFromSnapshot,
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

function resource(
  key: ResourceKey,
  data: unknown,
  sessions: readonly NavigationSessionSummary[] = [],
): ResourceState<unknown> {
  const scope = navigationViewScope(key);
  const entities = sessions.map((session, index) => ({
    key: `${scope}/entity/${index.toString(16).padStart(64, "0")}`,
    kind: "session",
    value: session,
  }));
  const slot = key.kind === "location" ? "session" : "sessions";
  const graph = normalizedGraphFromSnapshot({
    metadata: {},
    entities,
    containers: [
      {
        key: navigationRootContainerKey(key, slot),
        owner: { kind: "resource_root", slot },
        children: entities.map((entity) => entity.key),
      },
    ],
  });
  return {
    key,
    data,
    normalized: {
      key,
      graph,
      version: { generationId: "g1", revision: 1, etag: "e" },
      presence: "present",
    },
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
  return resource({ kind: "project", projectKey }, data, [...recent, ...archived]);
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

  // Initially project "p" is archived and expanded, so "local:s1" is observed with archived: true.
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
      [keyID(projectKey), projectResource("p", [], [summary("local:s1", true)])],
    ]),
  });

  const stop = startNavigationArchiveSync(store);
  try {
    expect(port.calls).toEqual([{ refs: ["local:s1", "s1"], archived: true }]);
    port.calls.length = 0;

    // Starting a new session in "p" clears the project archive and moves "local:s1" to archived: false.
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
        [keyID(projectKey), projectResource("p", [summary("local:s2", false), summary("local:s1", false)], [])],
      ]),
    });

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
        resource(
          pinSectionKey,
          {
            generation_id: "g1",
            revision: 1,
            sessions: [summary("local:pinned_unarchived", false), summary("local:pinned_archived", true)],
            remaining: 0,
          },
          [summary("local:pinned_unarchived", false), summary("local:pinned_archived", true)],
        ),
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

test("preserves source precedence and reconciles many rows without location entries in one pass", () => {
  const port = new ArchiveRecordingPort();
  setTranscriptCachePortForTests(port);
  const store = createNavigationStore({ persistence: memoryNavigationPersistence() });
  const projectKey: ResourceKey = { kind: "project", projectKey: "p" };
  const liveSectionKey: ResourceKey = { kind: "section", section: "live", offset: 0, limit: 50 };
  const pinCatalogKey: ResourceKey = { kind: "pin_catalog", offset: 0, limit: 100 };
  const pinSectionKey: ResourceKey = { kind: "pin_section", sectionId: "pins", offset: 0, limit: 50 };
  const locationKey: ResourceKey = { kind: "location", ref: "local:s0" };

  const manyRows = Array.from({ length: 250 }, (_, index) => summary(`local:s${index}`, index % 2 === 0));
  const locationData: NavigationSessionLocation = {
    ref: "local:s0",
    top_level_ref: "local:s0",
    top_level: true,
    tier: "recent",
    generation_id: "g1",
    revision: 1,
    session: summary("local:s0", false),
  };

  store.setState({
    visibleResourceKeys: new Set([keyID(liveSectionKey), keyID(pinSectionKey)]),
    resources: new Map([
      [keyID(projectKey), projectResource("p", manyRows, [])],
      [
        keyID(pinCatalogKey),
        resource(pinCatalogKey, {
          generation_id: "g1",
          revision: 1,
          pin_sections: [{ id: "pins", name: "Pins", count: 1 }],
          remaining: 0,
        }),
      ],
      [
        keyID(pinSectionKey),
        resource(pinSectionKey, { sessions: [summary("local:s1", false)] }, [summary("local:s1", false)]),
      ],
      [
        keyID(liveSectionKey),
        resource(liveSectionKey, { sessions: [summary("local:s1", true)] }, [summary("local:s1", true)]),
      ],
      [keyID(locationKey), resource(locationKey, locationData, [summary("local:s0", false)])],
    ]),
  });

  const stop = startNavigationArchiveSync(store);
  try {
    // location overrides project for local:s0 (archived: false); visible section overrides pin_section for local:s1 (archived: true).
    expect(port.calls).toContainEqual({ refs: ["local:s0", "s0"], archived: false });
    expect(port.calls).toContainEqual({ refs: ["local:s1", "s1"], archived: true });
    expect(port.calls).toHaveLength(250);
    port.calls.length = 0;

    // Unrelated refresh with many rows and no location entries writes only the changed row.
    const updatedRows = manyRows.map((row, index) => {
      if (index === 0 || index === 200) return summary(row.ref, false);
      if (index === 1) return summary(row.ref, true);
      return row;
    });
    store.setState({
      visibleResourceKeys: new Set([keyID(liveSectionKey), keyID(pinSectionKey)]),
      resources: new Map([[keyID(projectKey), projectResource("p", updatedRows, [])]]),
    });
    expect(port.calls).toEqual([{ refs: ["local:s200", "s200"], archived: false }]);
  } finally {
    stop();
  }
});
