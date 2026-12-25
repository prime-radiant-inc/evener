import {
	adoptedAnHourAgo,
	connect,
	evenerProject,
	type Fleet,
	fleet,
	hub,
	hubId,
	mount,
	navigation,
	rerender,
} from "./boardScreenHarnessTestUtils";
import type { ReactTestRenderer } from "react-test-renderer";
import { act } from "react-test-renderer";
import { manifest } from "@evener/appwire-client/testing/navigation";
import { expect, it } from "vitest";
import { settleMicrotasks } from "../renderNative.testkit";

const shows = (tree: ReactTestRenderer, section: string) =>
	tree.root.findAll((node) => node.props.testID === `project-section:${section}`).length > 0;

const counting = (projects: number, catalogs: Fleet["catalogs"]): Fleet => ({
	...fleet,
	manifest: manifest({
		catalogs: { projects: { count: projects }, archived_projects: { count: 0 }, test_runs: { count: 0 } },
	}),
	catalogs,
});

// The connection before this one read an empty catalog. Whether Projects
// shows is for the catalog of the connection in use to say.
it.each([
	["the catalog has gained a project", [evenerProject()], true],
	["the catalog is still empty", [], false],
] as const)("asks a new connection's own catalog whether Projects shows: %s", async (_name, projects, shown) => {
	const id = hubId();
	adoptedAnHourAgo(id);
	connect(id, hub(counting(1, { projects: [] })).client, "ready");
	const nav = navigation();
	const tree = await mount(nav);
	expect(shows(tree, "projects")).toBe(false);

	connect(id, null, "reconnecting");
	rerender(tree, nav);
	await settleMicrotasks();
	expect(shows(tree, "projects")).toBe(false);

	const next = hub(counting(1, { projects: [...projects] }));
	connect(id, next.client, "ready");
	rerender(tree, nav);
	await settleMicrotasks();
	expect(next.requests.filter((read) => read.resource === "catalog").map((read) => read.catalog)).toEqual(["projects"]);
	expect(shows(tree, "projects")).toBe(shown);
	act(() => tree.unmount());
});
