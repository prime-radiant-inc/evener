import type {
  NavigationProjectResource,
  NavigationSectionResource,
  NavigationSessionLocation,
  NavigationSessionSummary,
} from "@evener/appwire-client";
import {
  isNavigationUnavailable,
  type NavigationStore,
  type NavigationStoreState,
} from "@evener/appwire-client/state/navigation";
import { selectProjectSessionRefs, selectSessionArchived } from "./navigation/selectors";
import { syncOutlineCacheArchivedValue } from "./outlineTranscriptSync";

function collectRowRefs(rows: readonly NavigationSessionSummary[], out: Set<string>): void {
  for (const row of rows) {
    out.add(row.ref);
    collectRowRefs(row.children, out);
  }
}

function collectResourceSessionRefs(state: NavigationStoreState): Set<string> {
  const refs = new Set<string>();
  for (const { key, data, error } of state.resources.values()) {
    if (isNavigationUnavailable(error) || !data) continue;
    if (key.kind === "project") {
      const project = data as NavigationProjectResource;
      collectRowRefs(project.current.sessions, refs);
      collectRowRefs(project.recent.sessions, refs);
      collectRowRefs(project.archived.sessions, refs);
    } else if (key.kind === "project_page") {
      const page = data as { sessions?: NavigationSessionSummary[] };
      if (page.sessions) collectRowRefs(page.sessions, refs);
    } else if (key.kind === "section") {
      const section = data as NavigationSectionResource;
      collectRowRefs(section.sessions, refs);
    } else if (key.kind === "location") {
      const location = data as NavigationSessionLocation;
      refs.add(location.ref);
      if (location.session) collectRowRefs(location.session.children, refs);
    }
  }
  return refs;
}

/** Reconciles cached transcript archive flags in the background when settled
 * navigation updates (for example, starting a new session reopens an archived
 * project and returns its earlier sessions to normal tiers). */
export function startNavigationArchiveSync(navigation: NavigationStore): () => void {
  const seenArchivedProjects = new Set<string>();
  const reopenedProjects = new Set<string>();
  const seenSessionArchived = new Map<string, boolean>();

  const reconcile = (state: NavigationStoreState): void => {
    for (const { key, data, error } of state.resources.values()) {
      if (key.kind !== "catalog" || isNavigationUnavailable(error) || !data) continue;
      const catalog = data as { projects?: Array<{ key: string; is_archived?: boolean }> };
      if (key.catalog === "archived_projects") {
        for (const project of catalog.projects ?? []) {
          seenArchivedProjects.add(project.key);
          reopenedProjects.delete(project.key);
        }
      } else if (key.catalog === "projects") {
        for (const project of catalog.projects ?? []) {
          if (project.is_archived) {
            seenArchivedProjects.add(project.key);
            reopenedProjects.delete(project.key);
          } else if (seenArchivedProjects.delete(project.key)) {
            reopenedProjects.add(project.key);
          }
        }
      }
    }

    const reopenedRefs = new Set<string>();
    for (const projectKey of reopenedProjects) {
      for (const ref of selectProjectSessionRefs(projectKey, state)) reopenedRefs.add(ref);
    }

    for (const ref of collectResourceSessionRefs(state)) {
      const archived = selectSessionArchived(ref, state);
      if (archived === undefined) continue;
      const prev = seenSessionArchived.get(ref);
      seenSessionArchived.set(ref, archived);
      if ((prev !== undefined && prev !== archived) || (prev === undefined && !archived && reopenedRefs.has(ref))) {
        void syncOutlineCacheArchivedValue(ref, archived);
      }
    }
  };

  reconcile(navigation.getState());
  return navigation.subscribe((state, prevState) => {
    if (state.resources !== prevState.resources) reconcile(state);
  });
}
