import { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { type ComponentProps, createElement, type ReactNode } from "react";
import { act } from "react-test-renderer";
import { beforeEach, expect, it, vi } from "vitest";
import App from "./App";
import type { WorkspaceScreen } from "./src/WorkspaceScreen";
import { render, settleMicrotasks, unmountMountedTrees } from "./src/renderNative.testkit";
import { answerFleetRead, fleetSession } from "./src/session/fleetTestUtils";
import { share, sharePort } from "./src/share/shareTestkit";
import { type SharePort, shareFilesDirRelPath } from "./src/share/sharePayload";
import { ShareTargetSheet } from "./src/share/ShareTargetSheet";

const harness = vi.hoisted(() => ({
	connection: {} as Record<string, unknown>,
	port: null as SharePort | null,
	urlListeners: [] as ((event: { url: string }) => void)[],
}));

vi.mock("@react-navigation/native-stack", async () => ({
	createNativeStackNavigator: (await import("./src/navigationTestStack.testkit")).createTestStack,
}));
vi.mock("@react-navigation/native", async () => ({
	...(await import("@react-navigation/core")),
	NavigationContainer: (await import("@react-navigation/core")).BaseNavigationContainer,
	StackActions: (await import("@react-navigation/routers")).StackActions,
	DarkTheme: {},
	DefaultTheme: {},
}));
vi.mock("react-native", async () => ({
	...(await import("./src/renderNative.testkit")).nativeModuleMock(),
	Linking: {
		getInitialURL: async () => null,
		addEventListener: (_event: string, listener: (event: { url: string }) => void) => {
			harness.urlListeners.push(listener);
			return {
				remove: () => {
					harness.urlListeners = harness.urlListeners.filter((entry) => entry !== listener);
				},
			};
		},
	},
	AppState: { currentState: "active", addEventListener: () => ({ remove: () => {} }) },
}));
vi.mock("react-native-safe-area-context", () => ({
	SafeAreaProvider: (props: { children?: ReactNode }) => props.children ?? null,
}));
vi.mock("expo-status-bar", () => ({ StatusBar: () => null }));
vi.mock("expo-file-system", () => ({ Paths: { appleSharedContainers: {} } }));
vi.mock("expo-sqlite/kv-store", () => ({
	default: {},
	Storage: { getItemSync: () => null, setItemSync: () => {}, removeItemSync: () => {} },
}));
vi.mock("expo-symbols", () => ({ SymbolView: "SymbolView" }));
vi.mock("expo", () => ({ requireOptionalNativeModule: () => null }));
vi.mock("expo-camera", () => ({}));
vi.mock("expo-clipboard", () => ({}));
vi.mock("expo-crypto", () => ({ randomUUID: () => "app-root-uuid" }));
vi.mock("expo/fetch", () => ({}));
vi.mock("expo-sqlite", () => ({}));
vi.mock("expo-image-manipulator", () => ({}));
vi.mock("expo-image-picker", () => ({}));
vi.mock("expo-secure-store", () => ({}));
vi.mock("expo-web-browser", () => ({}));
vi.mock("react-native-enriched-markdown", () => ({}));
vi.mock("@react-navigation/elements", () => ({}));
vi.mock("react-native-reanimated", async () => (await import("./src/renderNative.testkit")).reanimatedModuleMock());
vi.mock("./src/ConnectionProvider", () => ({
	ConnectionProvider: (props: { children?: ReactNode }) => props.children ?? null,
	useConnection: () => harness.connection,
}));
vi.mock("./src/share/appGroupSharePort", () => ({ appGroupSharePort: () => harness.port as SharePort }));
vi.mock("./src/WorkspaceScreen", () => ({
	WorkspaceScreen: (props: ComponentProps<typeof WorkspaceScreen>) => createElement("WorkspaceShare", props),
}));
vi.mock("./src/hub/HubSheet", () => ({ HubSheet: () => null }));
vi.mock("./src/hubs/FirstRunScreen", () => ({ FirstRunScreen: () => null }));
vi.mock("./src/alerts/AlertBannerHost", () => ({ AlertBannerHost: () => null }));
vi.mock("./src/alerts/AlertsProvider", () => ({
	AlertsProvider: (props: { children?: ReactNode }) => props.children ?? null,
}));
vi.mock("./src/alerts/alertsContext", () => ({ useReportRoutes: () => () => {} }));
vi.mock("./src/rootStack", () => ({ useRootStackOptions: () => ({}) }));
vi.mock("./src/ui", () => ({
	ErrorMessage: () => null,
	useColors: () => ({
		background: "white",
		palette: { canvas: "white", inkMid: "black", accentInk: "blue", pressed: "gray", page: "white" },
	}),
	useTextScale: () => 1,
	allowFontScaling: true,
}));

beforeEach(() => {
	unmountMountedTrees();
	harness.urlListeners = [];
	const incoming = share("incoming", Date.UTC(2026, 10, 27));
	harness.port = sharePort([incoming]);
	harness.connection = {
		loading: false,
		initialLocation: { hubId: "hub-1", webPath: "/" },
		activeProfile: { id: "hub-1", name: "Work hub" },
		state: "ready",
		restorationError: null,
	};
});

it("routes an incoming share through its picker target and waits for the matching workspace receipt", async () => {
	const session = fleetSession("local:work", { title: "Build the picker", state: "active" });
	const fleet = { live: [session], needsYou: [], sources: [] };
	const client = Object.assign(new FakeClient("ready"), {
		request: (method: string, params: unknown) => Promise.resolve(answerFleetRead(fleet, method, params) as never),
		onNotification: () => () => {},
	});
	harness.connection.client = client;
	const tree = render(<App />);
	const port = harness.port as SharePort;
	await settleMicrotasks();
	const chooseSession = () =>
		tree.root.find(
			(node) =>
				node.props.accessibilityRole === "button" &&
				typeof node.props.accessibilityLabel === "string" &&
				(node.props.accessibilityLabel as string).startsWith("Build the picker,"),
		);
	await act(async () => {
		chooseSession().props.onPress();
		await settleMicrotasks();
	});
	const workspace = () => tree.root.find((node) => (node.type as string) === "WorkspaceShare");
	expect(workspace().props.route).toMatchObject({
		name: "Workspace",
		params: { hubId: "hub-1", path: "/s/local%3Awork" },
	});
	expect(tree.root.findAllByProps({ testID: "share-new-session" })).toHaveLength(0);
	expect(workspace().props.share).toMatchObject({ id: "incoming", hubId: "hub-1", path: "/s/local%3Awork" });
	expect(await port.list()).toHaveLength(1);

	await act(async () => {
		workspace().props.onSharePlaced("another-share", "/s/local%3Awork");
		await settleMicrotasks();
	});
	expect(workspace().props.share).toMatchObject({ id: "incoming", hubId: "hub-1", path: "/s/local%3Awork" });
	expect(await port.list()).toHaveLength(1);

	await act(async () => {
		workspace().props.onSharePlaced("incoming", "/s/local%3Awork");
		await settleMicrotasks();
	});
	expect(workspace().props.share).toBeUndefined();
	expect(await port.list()).toHaveLength(0);
});

it("forwards a file-bearing share intact and removes its record and copied files on placement", async () => {
	const file = {
		relPath: `${shareFilesDirRelPath("files-in")}/photo.heic`,
		name: "photo.heic",
		mediaType: "image/heic",
		size: 4,
	};
	const incoming = {
		id: "files-in",
		text: "",
		createdAt: new Date(Date.UTC(2026, 10, 27)).toISOString(),
		files: [file],
	};
	const port = sharePort([incoming], { [file.relPath]: "aGVpYw==" });
	harness.port = port;
	const tree = render(<App />);
	await settleMicrotasks();
	expect(port.fileUri?.(file.relPath)).not.toBeNull();

	const start = tree.root.find(
		(node) => node.props.accessibilityRole === "button" && node.props.accessibilityLabel === "New session",
	);
	await act(async () => {
		start.props.onPress();
		await settleMicrotasks();
	});
	const workspace = () => tree.root.find((node) => (node.type as string) === "WorkspaceShare");
	expect(workspace().props.route).toMatchObject({
		name: "Workspace",
		params: { hubId: "hub-1", path: "/new" },
	});
	expect(workspace().props.share).toMatchObject({
		id: "files-in",
		hubId: "hub-1",
		path: "/new",
		files: [file],
	});
	expect(workspace().props.sharePort).toBe(port);

	await act(async () => {
		workspace().props.onSharePlaced("files-in", "/new");
		await settleMicrotasks();
	});
	expect(workspace().props.share).toBeUndefined();
	expect(await port.list()).toHaveLength(0);
	expect(port.fileUri?.(file.relPath)).toBeNull();
});

it("offers a second share while the first waits unsent, then commits both on their receipts", async () => {
	const session = fleetSession("local:work", { title: "Build the picker", state: "active" });
	const fleet = { live: [session], needsYou: [], sources: [] };
	const client = Object.assign(new FakeClient("ready"), {
		request: (method: string, params: unknown) => Promise.resolve(answerFleetRead(fleet, method, params) as never),
		onNotification: () => () => {},
	});
	harness.connection.client = client;

	const firstFile = {
		relPath: `${shareFilesDirRelPath("share-one")}/one.heic`,
		name: "one.heic",
		mediaType: "image/heic",
		size: 4,
	};
	const secondFile = {
		relPath: `${shareFilesDirRelPath("share-two")}/two.heic`,
		name: "two.heic",
		mediaType: "image/heic",
		size: 6,
	};
	const first = {
		id: "share-one",
		text: "",
		createdAt: new Date(Date.UTC(2026, 10, 27)).toISOString(),
		files: [firstFile],
	};
	const second = {
		id: "share-two",
		text: "",
		createdAt: new Date(Date.UTC(2026, 10, 27, 0, 1)).toISOString(),
		files: [secondFile],
	};
	let backing = sharePort([first], { [firstFile.relPath]: "b25l" });
	const port: SharePort = {
		list: () => backing.list(),
		read: (name) => backing.read(name),
		remove: (name) => backing.remove(name),
		readFileBase64: (relPath) => backing.readFileBase64?.(relPath) ?? Promise.reject(new Error("no bytes")),
		fileUri: (relPath) => backing.fileUri?.(relPath) ?? null,
		removeDir: async (relPath) => {
			await backing.removeDir?.(relPath);
		},
	};
	harness.port = port;
	const tree = render(<App />);
	await settleMicrotasks();
	const chooseSession = () =>
		tree.root.find(
			(node) =>
				node.props.accessibilityRole === "button" &&
				typeof node.props.accessibilityLabel === "string" &&
				(node.props.accessibilityLabel as string).startsWith("Build the picker,"),
		);
	const workspace = () => tree.root.find((node) => (node.type as string) === "WorkspaceShare");
	const sheetItem = () => tree.root.findByType(ShareTargetSheet).props.route.params.item;

	// Share 1 is assigned to the workspace from its picker and waits for Send.
	await act(async () => {
		chooseSession().props.onPress();
		await settleMicrotasks();
	});
	expect(workspace().props.share).toMatchObject({ id: "share-one", path: "/s/local%3Awork" });
	expect(await port.list()).toHaveLength(1);
	expect(port.fileUri?.(firstFile.relPath)).not.toBeNull();

	// Share 2 lands while share 1 is unsent: the sheet offers share 2, not
	// the assigned share 1.
	backing = sharePort([first, second], { [firstFile.relPath]: "b25l", [secondFile.relPath]: "dHdv" });
	await act(async () => {
		for (const listener of harness.urlListeners) listener({ url: "evener-native://share" });
		await settleMicrotasks();
	});
	expect(sheetItem()).toMatchObject({ id: "share-two" });

	await act(async () => {
		chooseSession().props.onPress();
		await settleMicrotasks();
	});
	expect(workspace().props.share).toMatchObject({ id: "share-two", path: "/s/local%3Awork" });
	// Both shares stay on disk until their own receipts arrive.
	expect(await port.list()).toHaveLength(2);
	expect(port.fileUri?.(firstFile.relPath)).not.toBeNull();
	expect(port.fileUri?.(secondFile.relPath)).not.toBeNull();

	await act(async () => {
		workspace().props.onSharePlaced("share-one", "/s/local%3Awork");
		await settleMicrotasks();
	});
	expect(await port.list()).toHaveLength(1);
	expect(port.fileUri?.(firstFile.relPath)).toBeNull();
	expect(port.fileUri?.(secondFile.relPath)).not.toBeNull();

	await act(async () => {
		workspace().props.onSharePlaced("share-two", "/s/local%3Awork");
		await settleMicrotasks();
	});
	expect(workspace().props.share).toBeUndefined();
	expect(await port.list()).toHaveLength(0);
	expect(port.fileUri?.(firstFile.relPath)).toBeNull();
	expect(port.fileUri?.(secondFile.relPath)).toBeNull();
});
