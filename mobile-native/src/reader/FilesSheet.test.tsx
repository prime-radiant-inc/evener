// Files (spec 10.1, ruling 26): the session's documents, newest
// write first, each with its kind, title, path, length and age, and a blue dot
// when it's new or changed since you last opened it.
import { act, type ReactTestRenderer } from "react-test-renderer";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { hasTestID } from "../markerTestUtils";
import { pressable, render, renderedText, settle, unmountMountedTrees } from "../renderNative.testkit";
import type { SyncStringStorage } from "../syncStringStorage";
import { DocumentMemory } from "./documentMemory";
import { forgetDocumentSummaries } from "./documentSummaries";
import { FilesSheet } from "./FilesSheet";
import type { SessionDocument } from "./sessionDocuments";

const harness = vi.hoisted(() => ({ connection: {} as Record<string, unknown>, memory: null as unknown }));
const sheetNavigation = vi.hoisted(() => ({ goBack: vi.fn(), dispatch: vi.fn(), navigate: vi.fn() }));
const identity = vi.hoisted(() => ({
	listeners: [] as ((change: { hubId: string; from: string; to: string }) => void)[],
}));

vi.mock("../nativeMutationRuntime", () => ({
	subscribeNativeIdentities: (listener: (change: { hubId: string; from: string; to: string }) => void) => {
		identity.listeners.push(listener);
		return () => {
			identity.listeners = identity.listeners.filter((entry) => entry !== listener);
		};
	},
}));

vi.mock("react-native", async () => ({
	...(await import("../renderNative.testkit")).nativeModuleMock(),
	AppState: { currentState: "active", addEventListener: () => ({ remove: () => {} }) },
}));
vi.mock("@react-navigation/native", () => ({
	useNavigation: () => sheetNavigation,
	usePreventRemove: () => {},
}));
vi.mock("../ConnectionProvider", () => ({ useConnection: () => harness.connection }));
vi.mock("./nativeDocumentMemory", () => ({ documentMemory: () => harness.memory }));
vi.mock("expo-secure-store", () => ({
	getItemAsync: vi.fn(async (key: string) =>
		key === "evener.hub.studio"
			? JSON.stringify({ id: "studio", name: "Studio", origin: "https://hub.test", token: "secret" })
			: null,
	),
	setItemAsync: vi.fn(async () => {}),
	deleteItemAsync: vi.fn(async () => {}),
}));

const MINUTE = 60_000;
const PLAN = "docs/superpowers/plans/settle-race.md";
const DESIGN = "docs/design/flake-triage.md";
const CODE = "agent/retirement.go";
const ARTIFACTS_DIR = "/state/sessions/local-fix/artifacts";
const ARTIFACT_REFERENCE = {
	path: "report.md",
	cwd: ARTIFACTS_DIR,
	readTarget: `${ARTIFACTS_DIR}/report.md`,
	provenance: "absolute" as const,
	root: "artifacts" as const,
};
const bodies: Record<string, string> = {
	[PLAN]: `# Fix the settle/drain race\n\n${Array.from({ length: 140 }, (_, index) => `Line ${index + 1}.`).join("\n")}\n`,
	[DESIGN]: "# Flake triage\n\nOne line.\n",
	[CODE]: "package agent\n",
};

let memory: DocumentMemory;

function storage(): SyncStringStorage {
	const data = new Map<string, string>();
	return {
		getItemSync: (key) => data.get(key) ?? null,
		setItemSync: (key, value) => void data.set(key, value),
		removeItemSync: (key) => void data.delete(key),
	};
}

beforeEach(() => {
	forgetDocumentSummaries("studio");
	identity.listeners = [];
	sheetNavigation.goBack.mockReset();
	sheetNavigation.navigate.mockReset();
	harness.connection = { profiles: [{ id: "studio", name: "Studio", origin: "https://hub.test" }], state: "ready" };
	memory = new DocumentMemory(storage(), "studio");
	harness.memory = memory;
	vi.spyOn(globalThis, "fetch").mockImplementation(async (input) => {
		const path = new URL(String(input)).searchParams.get("path") ?? "";
		return new Response(bodies[path] ?? "", { headers: { "Content-Type": "text/plain; charset=utf-8" } });
	});
});
afterEach(() => {
	unmountMountedTrees();
	vi.restoreAllMocks();
});

const ago = (minutes: number) => new Date(Date.now() - minutes * MINUTE).toISOString();

async function sheet(documents: SessionDocument[]) {
	const params = { hubId: "studio", ref: "local:fix", title: "Fix race", cwd: "/work/owner", documents };
	const tree = render(
		<FilesSheet route={{ key: "files", name: "FilesSheet", params } as never} navigation={sheetNavigation as never} />,
	);
	await settle();
	return tree;
}

const rows = (tree: ReactTestRenderer) =>
	tree.root.findAll(
		(node) =>
			String(node.type) === "Pressable" &&
			node.props.accessibilityRole === "button" &&
			node.props.testID === "document-row",
	);
/** A row's length and age, after its path. */
const rowFacts = (row: ReturnType<typeof rows>[number] | undefined) =>
	(row?.findAll((node) => String(node.type) === "Text") ?? [])
		.flatMap((node) => node.children.filter((child) => typeof child === "string"))
		.filter((text) => text.startsWith(" · "))
		.join("")
		.split(" · ")
		.slice(1);
const dotted = (row: ReturnType<typeof rows>[number]) =>
	row.findAll((node) => String(node.type) === "SymbolView" && node.props.name === "circle.fill").length > 0;

it("lists each document with its kind, title, path, length and age, in the order it opened with", async () => {
	const tree = await sheet([
		{ path: DESIGN, kind: "Doc", updatedAt: ago(1) },
		{ path: PLAN, kind: "Plan", updatedAt: ago(3) },
		{ path: CODE, kind: "Code" },
	]);
	const text = renderedText(tree);
	expect(text).toContain("Fix the settle/drain race");
	expect(text).toContain(PLAN);
	const [length, age, ...more] = rowFacts(rows(tree)[1]);
	expect(length).toMatch(/^142\D/);
	expect(age).toMatch(/^3\D/);
	expect(more).toEqual([]);
	const labels = rows(tree).map((row) => String(row.props.accessibilityLabel).split(", "));
	expect(labels).toHaveLength(3);
	expect(labels[0]?.slice(0, 2)).toEqual(["Doc", "Flake triage"]);
	const [planKind, planTitle, planPath, planLength, planAge, planFresh, ...planRest] = labels[1] ?? [];
	expect([planKind, planTitle, planPath]).toEqual(["Plan", "Fix the settle/drain race", PLAN]);
	expect(planLength).toMatch(/^142\D/);
	expect(planAge).toMatch(/^3\D/);
	expect(planFresh).toBe("new");
	expect(planRest).toEqual([]);
	const [codeKind, codeTitle, codePath, codeLength, codeFresh, ...codeRest] = labels[2] ?? [];
	expect([codeKind, codeTitle, codePath]).toEqual(["Code", "retirement.go", "agent/retirement.go"]);
	expect(codeLength).toMatch(/^1\D/);
	expect(codeFresh).toBe("new");
	expect(codeRest).toEqual([]);
});

it("dots a document you haven't opened, and one written after your last read, and not one read since", async () => {
	const leave = (path: string, updatedAt: string) =>
		memory.left(
			{ sessionRef: "local:fix", path },
			{ title: "x", blocks: [], position: null, sessionTitle: "Fix race", updatedAt },
		);
	const written = ago(1);
	leave(PLAN, ago(10));
	leave(DESIGN, written);
	const tree = await sheet([
		{ path: CODE, kind: "Code", updatedAt: written },
		{ path: PLAN, kind: "Plan", updatedAt: written },
		{ path: DESIGN, kind: "Doc", updatedAt: written },
	]);
	expect(rows(tree).map(dotted)).toEqual([true, true, false]);
});

it("opens a document in the Reader over the session, after the sheet goes", async () => {
	const updatedAt = ago(3);
	const tree = await sheet([{ path: PLAN, kind: "Plan", updatedAt }]);
	const order: string[] = [];
	sheetNavigation.goBack.mockImplementation(() => order.push("goBack"));
	sheetNavigation.navigate.mockImplementation((name: string) => order.push(name));
	act(() => rows(tree)[0]?.props.onPress());
	expect(order).toEqual(["goBack", "Reader"]);
	expect(sheetNavigation.navigate).toHaveBeenCalledWith("Reader", {
		hubId: "studio",
		sessionRef: "local:fix",
		path: PLAN,
		reference: { path: PLAN, cwd: "/work/owner", readTarget: `/work/owner/${PLAN}`, provenance: "relative" },
		sessionTitle: "Fix race",
		updatedAt,
	});
});

it("opens a document for its original session while addressing a resumed session", async () => {
	const tree = await sheet([{ path: PLAN, kind: "Plan" }]);
	act(() => {
		for (const listener of identity.listeners) listener({ hubId: "studio", from: "local:fix", to: "local:fix-2" });
	});
	act(() => rows(tree)[0]?.props.onPress());
	expect(sheetNavigation.navigate).toHaveBeenCalledWith(
		"Reader",
		expect.objectContaining({
			sessionRef: "local:fix",
			messageSessionRef: "local:fix-2",
			reference: { path: PLAN, cwd: "/work/owner", readTarget: `/work/owner/${PLAN}`, provenance: "relative" },
		}),
	);
});

it("captures literal raw-space artifact paths from this sheet's owning cwd", async () => {
	const tree = await sheet([{ path: "docs/a raw.md", kind: "Doc" }]);
	act(() => rows(tree)[0]?.props.onPress());
	expect(sheetNavigation.navigate).toHaveBeenCalledWith("Reader", {
		hubId: "studio",
		sessionRef: "local:fix",
		path: "docs/a raw.md",
		reference: {
			path: "docs/a raw.md",
			cwd: "/work/owner",
			readTarget: "/work/owner/docs/a raw.md",
			provenance: "relative",
		},
		sessionTitle: "Fix race",
		updatedAt: undefined,
	});
});

it("opens a retained-root document with its binding and reads its summary by full target", async () => {
	const tree = await sheet([{ path: "report.md", kind: "Doc", reference: ARTIFACT_REFERENCE }]);
	const requested = vi
		.mocked(globalThis.fetch)
		.mock.calls.map(([input]) => new URL(String(input)).searchParams.get("path"));
	expect(requested).toContain(ARTIFACT_REFERENCE.readTarget);
	expect(renderedText(tree)).toContain(ARTIFACT_REFERENCE.readTarget);
	act(() => rows(tree)[0]?.props.onPress());
	expect(sheetNavigation.navigate).toHaveBeenCalledWith("Reader", {
		hubId: "studio",
		sessionRef: "local:fix",
		path: "report.md",
		reference: ARTIFACT_REFERENCE,
		sessionTitle: "Fix race",
		updatedAt: undefined,
	});
});

it("keys a retained-root document's freshness by its root, not the folder file of the same name", async () => {
	const written = ago(10);
	memory.left(
		{ sessionRef: "local:fix", path: "report.md", root: "artifacts" },
		{ title: "report", blocks: [], position: null, sessionTitle: "Fix race", updatedAt: written },
	);
	const tree = await sheet([
		{ path: "report.md", kind: "Doc", updatedAt: written },
		{ path: "report.md", kind: "Doc", updatedAt: written, reference: ARTIFACT_REFERENCE },
	]);
	expect(rows(tree).map(dotted)).toEqual([true, false]);
});

it("keys and opens a folder file and a retained-root file of the same name separately", async () => {
	const cwdDocument: SessionDocument = { path: "report.md", kind: "Doc" };
	const artifactDocument: SessionDocument = { path: "report.md", kind: "Doc", reference: ARTIFACT_REFERENCE };
	const tree = await sheet([cwdDocument, artifactDocument]);
	const list = tree.root.find((node) => typeof node.props.keyExtractor === "function");
	expect(list.props.keyExtractor(cwdDocument)).toBe("report.md");
	expect(list.props.keyExtractor(artifactDocument)).toBe(ARTIFACT_REFERENCE.readTarget);
	act(() => rows(tree)[0]?.props.onPress());
	expect(sheetNavigation.navigate).toHaveBeenLastCalledWith(
		"Reader",
		expect.objectContaining({
			path: "report.md",
			reference: {
				path: "report.md",
				cwd: "/work/owner",
				readTarget: "/work/owner/report.md",
				provenance: "relative",
			},
		}),
	);
	act(() => rows(tree)[1]?.props.onPress());
	expect(sheetNavigation.navigate).toHaveBeenLastCalledWith(
		"Reader",
		expect.objectContaining({ path: "report.md", reference: ARTIFACT_REFERENCE }),
	);
});

it("says so when the session has no documents", async () => {
	const tree = await sheet([]);
	expect(rows(tree)).toEqual([]);
	expect(hasTestID(tree, "files-empty")).toBe(true);
});

it("closes with Done", async () => {
	const tree = await sheet([]);
	act(() => pressable(tree, "Done")?.props.onPress());
	expect(sheetNavigation.goBack).toHaveBeenCalledOnce();
});
