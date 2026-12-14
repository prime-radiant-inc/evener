// The reads behind the Board's Projects and Archived sections (spec 7.1). An
// older hub's test-run catalog has its own browser; its rows show by archive status.
import type { NavigationCatalogs } from "@evener/appwire-client";
import { projectAddress, projectDisplayKey } from "@evener/appwire-client/state/navigation";
import { useIsFocused } from "@react-navigation/native";
import { useEffect, useMemo, useRef, useSyncExternalStore } from "react";
import { useConnection } from "../ConnectionProvider";
import {
	createProjectBrowserController,
	type ProjectBrowserController,
	type ProjectCatalog,
	type ProjectSessionTier,
} from "../projectBrowser";
import { type ProjectSection, type ProjectsView, projectSection, projectsView } from "./projectTree";

export const PROJECT_SECTIONS: readonly ProjectSection[] = ["projects", "archived"];
const CATALOGS: Record<ProjectSection, ProjectCatalog> = {
	projects: "projects",
	archived: "archived_projects",
};
/** Older hubs still list test-run projects here. It is not a section. */
const LEGACY_CATALOG: ProjectCatalog = "test_runs";
const TIERS: readonly ProjectSessionTier[] = ["current", "recent", "archived"];
const EMPTY_VIEW: ProjectsView = { projects: [], loaded: false, remaining: 0, pages: new Map() };
const noSnapshot = () => null;
const noSubscription = () => () => {};

export interface ProjectSectionData {
	view: ProjectsView;
	count: number;
	/** Null while the connection isn't ready. */
	controller: ProjectBrowserController | null;
	/** Reads the section's catalog, unless it has loaded or is loading. */
	open(): void;
	/** Reads the next project page from the section's catalog, or the older
	 * hub's catalog while that is what the section's more row counts. */
	loadMoreProjects(): void;
}

export function useProjectSections(hubId: string, catalogs: NavigationCatalogs | undefined) {
	const { client, activeProfile, state } = useConnection();
	const focused = useIsFocused();
	// A client rejects every request until it is ready, so only a ready one
	// gets browsers; a client ready again after a drop gets fresh ones.
	const ready = activeProfile?.id === hubId && state === "ready" ? client : null;
	const controllers = useMemo(
		() =>
			ready
				? {
						projects: createProjectBrowserController(ready, CATALOGS.projects),
						archived: createProjectBrowserController(ready, CATALOGS.archived),
						legacy: createProjectBrowserController(ready, LEGACY_CATALOG),
					}
				: null,
		[ready],
	);
	useEffect(
		() => () => {
			for (const controller of Object.values(controllers ?? {})) controller.dispose();
		},
		[controllers],
	);
	// The older catalog has no fold of its own. Read it while the Board is
	// visible and cancel its retries when the hub confirms it is empty.
	const legacyCount = catalogs?.test_runs.count;
	const hasLegacy = !!legacyCount;
	useEffect(() => {
		if (!controllers) return;
		for (const controller of Object.values(controllers)) {
			if (!focused || (controller === controllers.legacy && !hasLegacy)) controller.pause();
			else {
				controller.resume();
				readWhatNeverLanded(controller);
				if (controller === controllers.legacy) void controller.initialLoad();
			}
		}
	}, [controllers, focused, hasLegacy]);

	const views: Record<ProjectSection, ProjectsView> = {
		projects: useSectionView(hubId, controllers?.projects ?? null),
		archived: useSectionView(hubId, controllers?.archived ?? null),
	};
	const legacy = useSectionView(hubId, controllers?.legacy ?? null, legacyCount === 0);
	// Older hubs sort both kinds by name. Either section can need the next page.
	const merged = useMemo(
		() => ({
			projects: withLegacy(views.projects, legacy, "projects"),
			archived: withLegacy(views.archived, legacy, "archived"),
		}),
		[views.projects, views.archived, legacy],
	);
	const section = (name: ProjectSection): ProjectSectionData => {
		const controller = controllers?.[name] ?? null;
		const loaded = views[name].projects.length;
		// Only the rows already read from the mixed catalog have a known section.
		const legacyRows = merged[name].projects.length - loaded;
		return {
			view: merged[name],
			count: Math.max(catalogs?.[CATALOGS[name]].count ?? 0, loaded) + legacyRows,
			controller,
			open: () => void controller?.initialLoad(),
			loadMoreProjects: () => {
				const page = controller?.getSnapshot().projects;
				if (page?.loaded && page.remaining > 0 && !page.error && !page.loading) void controller?.loadMoreProjects();
				else if (legacy.remaining > 0) void controllers?.legacy.loadMoreProjects();
			},
		};
	};
	return {
		projects: section("projects"),
		archived: section("archived"),
		legacy: {
			view: legacy,
			controller: controllers?.legacy ?? null,
		},
	};
}

/** A section's projects plus the legacy rows for its archive status and pages. */
function withLegacy(view: ProjectsView, legacy: ProjectsView, section: ProjectSection): ProjectsView {
	const rows = legacy.projects
		.filter((project) => projectSection(project) === section)
		.map((project) => ({ ...project, key: projectDisplayKey(project.key, LEGACY_CATALOG) }));
	if (rows.length === 0 && !legacy.remaining) return view;
	const pages = new Map(view.pages);
	for (const project of rows) {
		const fromLegacy = legacy.pages.get(projectAddress(project.key).projectKey);
		if (fromLegacy) pages.set(project.key, fromLegacy);
	}
	return {
		...view,
		projects: [...view.projects, ...rows],
		remaining: view.remaining + legacy.remaining,
		pages,
	};
}

/** What one section shows: its browser's reads where they have landed, and
 * the view shown before until they do. A new hub starts from nothing, and a
 * manifest that counts no legacy projects drops the view shown before. */
function useSectionView(
	hubId: string,
	controller: ProjectBrowserController | null,
	confirmedEmpty = false,
): ProjectsView {
	const snapshot = useSyncExternalStore(controller?.subscribe ?? noSubscription, controller?.getSnapshot ?? noSnapshot);
	const shown = useRef<{ hubId: string; view: ProjectsView } | null>(null);
	const retained = shown.current?.hubId === hubId ? shown.current.view : null;
	// Recomputed only when the reads change: `retained` is the view this
	// computed last, so it adds nothing new between two snapshots.
	const view = useMemo(() => {
		if (confirmedEmpty) return EMPTY_VIEW;
		return snapshot ? projectsView(snapshot, retained) : (retained ?? EMPTY_VIEW);
	}, [snapshot, hubId, confirmedEmpty]);
	useEffect(() => {
		shown.current = { hubId, view };
	}, [hubId, view]);
	return view;
}

/** Reads again the catalog after a failed read, and each shown project's
 * tiers whose first read failed or was cancelled when the Board went out of
 * view. */
function readWhatNeverLanded(controller: ProjectBrowserController): void {
	const { projects, groups } = controller.getSnapshot();
	if (projects.error && !projects.loading) void controller.retry();
	for (const group of groups)
		if (group.expanded)
			for (const tier of TIERS)
				if (!group[tier].loaded && !group[tier].loading) void controller.retry(group.project.key, tier);
}

/** Expands the projects whose rows are on screen and collapses the rest, so
 * the browser reads exactly the pages the section shows. */
export function showExpanded(controller: ProjectBrowserController, expanded: ReadonlySet<string>): void {
	const { projects, groups } = controller.getSnapshot();
	for (const project of projects.rows) {
		const group = groups.find((candidate) => candidate.project.key === project.key);
		if (expanded.has(project.key)) {
			if (!group?.expanded) void controller.expand(project.key);
		} else if (group?.expanded) controller.collapse(project.key);
	}
}
