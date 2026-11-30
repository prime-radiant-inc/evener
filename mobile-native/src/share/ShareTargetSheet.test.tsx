import { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { type AnyNotification, formatBytes, type SearchResponse } from "@evener/appwire-client";
import type { ReactTestRenderer } from "react-test-renderer";
import { act } from "react-test-renderer";
import { beforeEach, expect, it, vi } from "vitest";
import type { ConversationClientLike } from "../conversation/services/conversation";
import { answerFleetRead, type FleetShape, fleetSession } from "../session/fleetTestUtils";
import {
	alertRequests,
	render,
	renderedText,
	settleMicrotasks,
	unmountMountedTrees,
	until,
} from "../renderNative.testkit";
import { ShareTargetSheet } from "./ShareTargetSheet";
import type { SharedFile, SharedPayload } from "./sharePayload";

const harness = vi.hoisted(() => ({
	connection: {} as Record<string, unknown>,
	kv: new Map<string, string>(),
}));

vi.mock("../ConnectionProvider", () => ({ useConnection: () => harness.connection }));
vi.mock("react-native", async () => ({
	...(await import("../renderNative.testkit")).nativeModuleMock(),
	Linking: { getInitialURL: async () => null, addEventListener: () => ({ remove: () => {} }) },
}));
vi.mock("expo-file-system", () => ({ Paths: { appleSharedContainers: {} }, File: class {}, Directory: class {} }));
vi.mock("expo-sqlite/kv-store", () => ({
	Storage: {
		getItemSync: (key: string) => harness.kv.get(key) ?? null,
		setItemSync: (key: string, value: string) => harness.kv.set(key, value),
		removeItemSync: (key: string) => harness.kv.delete(key),
	},
}));
vi.mock("../board/hubSeen", async (importOriginal) => ({
	...(await importOriginal<typeof import("../board/hubSeen")>()),
	useBoardSeen: () => ({ isSeen: () => true, markSeen: () => {} }),
}));

const at = (minute: number) => new Date(Date.UTC(2026, 8, 26, 12, minute)).toISOString();
const failing = fleetSession("local:fail", { title: "Fix retry loop", state: "errored", updated_at: at(2) });
const working = fleetSession("local:work", { title: "Build the picker", state: "active", updated_at: at(1) });
const resting = fleetSession("local:rest", { title: "Old notes", state: "idle", updated_at: at(5) });
const fleet: FleetShape = { live: [resting, working, failing], needsYou: [failing], sources: [] };
const past = {
	id: "archived",
	title: "Quarterly report",
	project: "reports",
	state: "ended",
	age: "3d",
	ref: "local:report",
};

beforeEach(() => {
	harness.kv.clear();
	unmountMountedTrees();
});

function hub() {
	const searches: string[] = [];
	const searcher = vi.fn();
	const listeners = new Set<(event: AnyNotification) => void>();
	const client: ConversationClientLike = Object.assign(new FakeClient("ready"), {
		request: (method: string, params: unknown) => {
			if (method === "evener/search") {
				searcher(method, params);
				const query = (params as { query: string }).query.toLowerCase();
				searches.push(query);
				const results: SearchResponse = {
					live: fleet.live
						.filter((row) => row.title.toLowerCase().includes(query))
						.map((row) => ({
							id: row.session_id,
							title: row.title,
							project: row.project,
							state: row.state,
							age: "2m",
							ref: row.ref,
						})),
					past: past.title.toLowerCase().includes(query) ? [past] : [],
				};
				return Promise.resolve(results as never);
			}
			const answer = answerFleetRead(fleet, method, params);
			if (answer === undefined) return Promise.resolve({} as never);
			return Promise.resolve(answer as never);
		},
		onNotification: (listener) => {
			listeners.add(listener);
			return () => listeners.delete(listener);
		},
	} as Omit<ConversationClientLike, "state" | "onReady" | "onStateChange">);
	return { client, searches, searcher };
}

function connect(client: unknown, state = "ready") {
	harness.connection = {
		client,
		state,
		activeProfile: { id: "hub-1", name: "Work hub" },
		fatal: false,
	};
}

const share: SharedPayload = { id: "share-1", text: "What I shared", createdAt: at(0) };

function fileFor(id: string, name: string, size: number, mediaType = "image/jpeg"): SharedFile {
	return { relPath: `share-files/${id}/${name}`, name, mediaType, size };
}

const photo = fileFor("share-2", "0-photo.jpg", 2 * 1024 * 1024);
const report = fileFor("share-2", "1-report.pdf", 15 * 1024, "application/pdf");
const fileOnlyShare: SharedPayload = { id: "share-2", text: "   ", createdAt: at(0), files: [photo, report] };
const textShare: SharedPayload = { id: "share-3", text: "Look at this", createdAt: at(0), files: [photo] };

function sheet(
	navigation: { replace: ReturnType<typeof vi.fn>; goBack: ReturnType<typeof vi.fn> },
	onChoose = vi.fn(),
	item: SharedPayload = share,
) {
	return (
		<ShareTargetSheet
			navigation={navigation as never}
			route={{ key: "ShareTarget", name: "ShareTarget", params: { item } } as never}
			onChoose={onChoose}
		/>
	);
}

/** Every accessibility label the sheet renders. */
const labels = (tree: ReactTestRenderer) =>
	tree.root
		.findAll((node) => typeof node.props.accessibilityLabel === "string")
		.map((node) => node.props.accessibilityLabel as string);

/** The row for a session, by the first part of its spoken label: the Board's
 * own row and result row lead with the title and add state, age and project. */
const rowTitled = (tree: ReactTestRenderer, title: string) =>
	tree.root.find(
		(node) =>
			node.props.accessibilityRole === "button" &&
			typeof node.props.accessibilityLabel === "string" &&
			(node.props.accessibilityLabel as string).startsWith(`${title},`),
	);

const nodesWithTestID = (tree: ReactTestRenderer, testID: string) =>
	tree.root.findAll((node) => node.props.testID === testID);

it("lists live sessions in attention order", async () => {
	const { client } = hub();
	connect(client);
	const navigation = { replace: vi.fn(), goBack: vi.fn() };
	const tree = render(sheet(navigation));
	await settleMicrotasks();
	const rendered = labels(tree);
	const position = (title: string) => rendered.findIndex((label) => label.startsWith(`${title},`));
	expect(position("Fix retry loop")).toBeLessThan(position("Build the picker"));
	expect(position("Build the picker")).toBeLessThan(position("Old notes"));
});

it("hands the selected session to the hub workspace", async () => {
	const { client } = hub();
	connect(client);
	const navigation = { replace: vi.fn(), goBack: vi.fn() };
	const onChoose = vi.fn();
	const tree = render(sheet(navigation, onChoose));
	await settleMicrotasks();
	act(() => rowTitled(tree, "Build the picker").props.onPress());
	expect(onChoose).toHaveBeenCalledWith("hub-1", "/s/local%3Awork", share);
});

it("starts a new session with the share when New session is chosen", async () => {
	const { client } = hub();
	connect(client);
	const navigation = { replace: vi.fn(), goBack: vi.fn() };
	const onChoose = vi.fn();
	const tree = render(sheet(navigation, onChoose));
	await settleMicrotasks();
	act(() => tree.root.find((node) => node.props.testID === "share-new-session").props.onPress());
	expect(onChoose).toHaveBeenCalledWith("hub-1", "/new", share);
});

it("summarizes a file-only share with names and sizes", async () => {
	const { client } = hub();
	connect(client);
	const tree = render(sheet({ replace: vi.fn(), goBack: vi.fn() }, vi.fn(), fileOnlyShare));
	await settleMicrotasks();
	expect(nodesWithTestID(tree, "share-files-summary")).toHaveLength(1);
	const rendered = renderedText(tree);
	for (const file of fileOnlyShare.files ?? []) {
		expect(rendered).toContain(file.name);
		expect(rendered).toContain(formatBytes(file.size));
	}
});

it("shows both the text and the file summary for a mixed share", async () => {
	const { client } = hub();
	connect(client);
	const tree = render(sheet({ replace: vi.fn(), goBack: vi.fn() }, vi.fn(), textShare));
	await settleMicrotasks();
	expect(nodesWithTestID(tree, "share-text-preview")).toHaveLength(1);
	expect(nodesWithTestID(tree, "share-files-summary")).toHaveLength(1);
	const rendered = renderedText(tree);
	expect(rendered).toContain(textShare.text);
	for (const file of textShare.files ?? []) {
		expect(rendered).toContain(file.name);
		expect(rendered).toContain(formatBytes(file.size));
	}
});

it("omits the text block for a file-only share", async () => {
	const { client } = hub();
	connect(client);
	const tree = render(sheet({ replace: vi.fn(), goBack: vi.fn() }, vi.fn(), fileOnlyShare));
	await settleMicrotasks();
	expect(nodesWithTestID(tree, "share-text-preview")).toHaveLength(0);
	expect(nodesWithTestID(tree, "share-files-summary")).toHaveLength(1);
});

it("shows no file summary for a text-only share", async () => {
	const { client } = hub();
	connect(client);
	const tree = render(sheet({ replace: vi.fn(), goBack: vi.fn() }));
	await settleMicrotasks();
	expect(nodesWithTestID(tree, "share-text-preview")).toHaveLength(1);
	expect(nodesWithTestID(tree, "share-files-summary")).toHaveLength(0);
});

it("forwards the share's files when a new session is chosen", async () => {
	const { client } = hub();
	connect(client);
	const onChoose = vi.fn();
	const tree = render(sheet({ replace: vi.fn(), goBack: vi.fn() }, onChoose, fileOnlyShare));
	await settleMicrotasks();
	act(() => tree.root.find((node) => node.props.testID === "share-new-session").props.onPress());
	expect(onChoose).toHaveBeenCalledWith("hub-1", "/new", fileOnlyShare);
});

it("searches with the Board's backend and offers a past result", async () => {
	const { client, searches } = hub();
	connect(client);
	const navigation = { replace: vi.fn(), goBack: vi.fn() };
	const onChoose = vi.fn();
	const tree = render(sheet(navigation, onChoose));
	await settleMicrotasks();
	const field = tree.root.find((node) => node.props.accessibilityLabel === "Search sessions");
	act(() => field.props.onChangeText("report"));
	await until(() => expect(searches.at(-1)).toBe("report"));
	expect(searches.at(-1)).toBe("report");
	const row = rowTitled(tree, "Quarterly report");
	act(() => row.props.onPress());
	await settleMicrotasks();
	expect(onChoose).toHaveBeenCalledWith("hub-1", "/s/local%3Areport", share);
});

it("offers no sessions and searches nothing while the hub is not ready", async () => {
	const { searcher } = hub();
	// No hub configured at all, which is the case New session cannot answer.
	harness.connection = { client: null, state: "reconnecting", activeProfile: null, fatal: false };
	const navigation = { replace: vi.fn(), goBack: vi.fn() };
	const tree = render(sheet(navigation));
	await settleMicrotasks();
	// No live rows: none of the fleet's titles is a row.
	const row = (title: string) =>
		tree.root.findAll(
			(node) =>
				node.props.accessibilityRole === "button" &&
				typeof node.props.accessibilityLabel === "string" &&
				(node.props.accessibilityLabel as string).startsWith(`${title},`),
		);
	expect(row("Build the picker")).toEqual([]);
	// Typing starts no search: there is no client to ask.
	const field = tree.root.find((node) => node.props.accessibilityLabel === "Search sessions");
	act(() => field.props.onChangeText("report"));
	await settleMicrotasks();
	expect(searcher).not.toHaveBeenCalled();
	// New session needs a hub to start on; with none the row is disabled, so
	// the share is not handed to a sheet that would immediately close.
	const newSession = tree.root.find((node) => node.props.testID === "share-new-session");
	expect(newSession.props.disabled).toBe(true);
});

it("releases the intake when the sheet closes without choosing", async () => {
	const { client } = hub();
	connect(client);
	const navigation = { replace: vi.fn(), goBack: vi.fn() };
	const onClosed = vi.fn();
	const tree = render(
		<ShareTargetSheet
			navigation={navigation as never}
			route={{ key: "ShareTarget", name: "ShareTarget", params: { item: share } } as never}
			onChoose={vi.fn()}
			onClosed={onClosed}
		/>,
	);
	await settleMicrotasks();
	act(() => tree.unmount());
	expect(onClosed).toHaveBeenCalledTimes(1);
});

it("discards the share only when the destructive confirmation is pressed", async () => {
	const { client } = hub();
	connect(client);
	const navigation = { replace: vi.fn(), goBack: vi.fn(), setOptions: vi.fn() };
	const onDiscarded = vi.fn();
	render(
		<ShareTargetSheet
			navigation={navigation as never}
			route={{ key: "ShareTarget", name: "ShareTarget", params: { item: fileOnlyShare } } as never}
			onChoose={vi.fn()}
			onDiscarded={onDiscarded}
		/>,
	);
	await settleMicrotasks();
	const cancel = navigation.setOptions.mock.calls.at(-1)?.[0]?.headerLeft as () => { props: { onPress(): void } };
	act(() => cancel().props.onPress());
	const request = alertRequests.at(-1);
	const discard = request?.buttons?.find((button) => button.style === "destructive");
	expect(request?.buttons).toHaveLength(2);
	expect(discard).toBeDefined();
	act(() => discard?.onPress?.());
	expect(onDiscarded).toHaveBeenCalledWith(fileOnlyShare);
	expect(navigation.goBack).toHaveBeenCalled();
});
