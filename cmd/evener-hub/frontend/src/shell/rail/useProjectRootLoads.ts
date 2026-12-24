import type { ProjectSortKey } from "@evener/appwire-client/state/navigation";
import { useCallback, useEffect, useRef } from "react";
import { selectProjectResource } from "../../stores/navigation/selectors";
import { navigationStore } from "../../stores/navigation/store";
import { type IsExpanded, projectLoadExpansionKeys, type RailGroupingMode } from "./railNodes";
import type { RailResources } from "./railPending";
import { allRailProjects, projectRootKeyID } from "./railResources";

/** Loads each expanded project's root once per client generation, and hands
 * the rail the in-flight guard plus a stable per-project retry callback. */
export function useProjectRootLoads(
  resources: RailResources,
  navigationMode: string,
  isExpanded: IsExpanded,
  groupingMode: RailGroupingMode,
  projectSortKey: ProjectSortKey | "",
) {
  const rootLoadsInFlight = useRef(new Set<string>());
  const rootGeneration = useRef("");
  const loadProjectRoot = useCallback(
    (key: string) => {
      const id = projectRootKeyID(key, projectSortKey);
      if (rootLoadsInFlight.current.has(id)) return;
      rootLoadsInFlight.current.add(id);
      const project = projectSortKey
        ? navigationStore.getState().loadProject(key, projectSortKey)
        : navigationStore.getState().loadProject(key);
      void Promise.resolve(project)
        .catch(() => undefined)
        .finally(() => rootLoadsInFlight.current.delete(id));
    },
    [projectSortKey],
  );
  const currentLoadProjectRoot = useRef(loadProjectRoot);
  const currentSortKey = useRef(projectSortKey);
  const projectRetryCallbacks = useRef(new Map<string, () => void>());
  const projectRetryCallback = useCallback((key: string): (() => void) => {
    const cached = projectRetryCallbacks.current.get(key);
    if (cached) return cached;
    const retry = () => {
      rootLoadsInFlight.current.delete(projectRootKeyID(key, currentSortKey.current));
      currentLoadProjectRoot.current(key);
    };
    projectRetryCallbacks.current.set(key, retry);
    return retry;
  }, []);
  useEffect(() => {
    currentLoadProjectRoot.current = loadProjectRoot;
    currentSortKey.current = projectSortKey;
    const ownedKeys = new Set(allRailProjects(resources).map((project) => project.key));
    for (const key of projectRetryCallbacks.current.keys()) {
      if (!ownedKeys.has(key)) projectRetryCallbacks.current.delete(key);
    }
  }, [loadProjectRoot, projectSortKey, resources]);
  useEffect(() => {
    if (navigationMode !== "v3") return;
    const generation = navigationStore.getState().clientGenerationID;
    if (generation !== rootGeneration.current) {
      rootLoadsInFlight.current.clear();
      rootGeneration.current = generation;
    }
    for (const project of allRailProjects(resources)) {
      if ((project.session_count ?? 0) === 0) continue;
      const expanded = projectLoadExpansionKeys(project, groupingMode).some((id) =>
        isExpanded(id, project.default_expanded ?? false),
      );
      if (!expanded) continue;
      // "Loaded" is judged on the order this read names, not the project the
      // rail renders: while recent activity's root is in flight the rail shows
      // the default order's rows, and treating those as this key's rows would
      // never fetch the order the reader asked for.
      const scoped = selectProjectResource(project.key, projectSortKey || undefined)(navigationStore.getState());
      if (scoped && (scoped.data !== null || scoped.error !== null || scoped.normalized?.presence === "gone")) continue;
      loadProjectRoot(project.key);
    }
  }, [navigationMode, resources, isExpanded, loadProjectRoot, groupingMode, projectSortKey]);
  return { rootLoadsInFlight, loadProjectRoot, projectRetryCallback };
}
