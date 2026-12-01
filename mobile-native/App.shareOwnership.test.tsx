// One stale share is offered to a second conversation, and the first
// conversation's send must not retire the record the second is still reading
// from (#8121). The app root, the real hub workspace and the share picker take
// part, so the receipt key, the intake owner and the App Group record are all
// the production ones.
import { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import type { ReactNode } from "react";
import { act } from "react-test-renderer";
import { beforeEach, expect, it, vi } from "vitest";
import App from "./App";
import { HubWebView } from "./src/hubWeb/HubWebView";
import { render, settle, settleMicrotasks, unmountMountedTrees } from "./src/renderNative.testkit";
import { answerFleetRead, fleetSession } from "./src/session/fleetTestUtils";
import type { SharedPayload, SharePort } from "./src/share/sharePayload";
import { shareFilesDirRelPath } from "./src/share/sharePayload";
import { sharePort } from "./src/share/shareTestkit";

const harness = vi.hoisted(() => ({
	connection: {} as Record<string, unknown>,
	port: null as SharePort | null,
	reads: [] as (() => void)[],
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
	SafeAreaView: (props: { children?: ReactNode }) => props.children ?? null,
	useSafeAreaInsets: () => ({ top: 0, left: 0, right: 0, bottom: 0 }),
}));
vi.mock("expo-status-bar", () => ({ StatusBar: () => null }));
vi.mock("expo-file-system", () => ({ Paths: { appleSharedContainers: {} }, File: class {}, Directory: class {} }));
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
vi.mock("expo-secure-store", () => ({ getItemAsync: async () => null }));
vi.mock("expo-web-browser", () => ({}));
vi.mock("react-native-enriched-markdown", () => ({}));
vi.mock("@react-navigation/elements", () => ({}));
vi.mock("react-native-reanimated", async () => (await import("./src/renderNative.testkit")).reanimatedModuleMock());
vi.mock("./src/ConnectionProvider", () => ({
	ConnectionProvider: (props: { children?: ReactNode }) => props.children ?? null,
	useConnection: () => harness.connection,
}));
vi.mock("./src/share/appGroupSharePort", () => ({ appGroupSharePort: () => harness.port as SharePort }));
vi.mock("./src/hub/HubSheet", () => ({ HubSheet: () => null }));
vi.mock("./src/hubs/FirstRunScreen", () => ({ FirstRunScreen: () => null }));
vi.mock("./src/alerts/AlertBannerHost", () => ({ AlertBannerHost: () => null }));
vi.mock("./src/alerts/AlertsProvider", () => ({
	AlertsProvider: (props: { children?: ReactNode }) => props.children ?? null,
}));
vi.mock("./src/rootStack", () => ({ useRootStackOptions: () => ({}) }));
vi.mock("./src/alerts/alertsContext", () => ({
	useReportRoutes: () => () => {},
	useHoldAlerts: () => {},
	useWorkspaceDocument: () => {},
}));
vi.mock("./src/ui", () => ({
	ErrorMessage: () => null,
	useColors: () => ({
		background: "white",
		palette: { canvas: "white", inkMid: "black", accentInk: "blue", pressed: "gray", page: "white" },
	}),
	useTextScale: () => 1,
	allowFontScaling: true,
}));

const ORIGIN = "https://desk.example";
const FIRST = "/s/local%3Afirst";
const SECOND = "/s/local%3Asecond";
const ID = "retargeted";
const REL_PATH = `${shareFilesDirRelPath(ID)}/photo.txt`;

beforeEach(() => {
	unmountMountedTrees();
	harness.urlListeners = [];
	const incoming: SharedPayload = {
		id: ID,
		text: "shared-sentinel",
		createdAt: new Date(Date.UTC(2026, 10, 27)).toISOString(),
		files: [{ relPath: REL_PATH, name: "photo.txt", mediaType: "text/plain", size: 3 }],
	};
	const directory = sharePort([incoming], { [REL_PATH]: "aGk=" });
	// Every file read waits for the test, so a stream is mid-file exactly when
	// the next assertion runs.
	harness.reads.length = 0;
	harness.port = {
		...directory,
		readFileBase64: () =>
			new Promise<string>((resolve) => {
				harness.reads.push(() => resolve("aGk="));
			}),
	};
	harness.connection = {
		loading: false,
		initialLocation: { hubId: "hub-1", webPath: "/" },
		activeProfile: { id: "hub-1", name: "Work hub", origin: ORIGIN },
		state: "ready",
		restorationError: null,
	};
});

it("keeps a retargeted share streaming when its superseded destination is placed", async () => {
	const first = fleetSession("local:first", { title: "First conversation", state: "active" });
	const second = fleetSession("local:second", { title: "Second conversation", state: "active" });
	const fleet = { live: [first, second], needsYou: [], sources: [] };
	const client = Object.assign(new FakeClient("ready"), {
		request: (method: string, params: unknown) => Promise.resolve(answerFleetRead(fleet, method, params) as never),
		onNotification: () => () => {},
	});
	harness.connection.client = client;
	const postMessage = vi.fn();
	const tree = render(<App />, {
		createNodeMock: (node) => (node.type === "WebView" ? { postMessage } : null),
	});
	const port = harness.port as SharePort;
	const reads = () => harness.reads;
	await settleMicrotasks();
	const pick = (title: string) =>
		tree.root.find(
			(node) =>
				node.props.accessibilityRole === "button" &&
				typeof node.props.accessibilityLabel === "string" &&
				(node.props.accessibilityLabel as string).startsWith(`${title},`),
		);
	const workspace = () => tree.root.findByType(HubWebView);
	const page = () => tree.root.findByType("WebView" as never);
	const message = (data: object, path: string) =>
		act(() => page().props.onMessage({ nativeEvent: { url: ORIGIN + path, data: JSON.stringify(data) } }));
	const frames = () => postMessage.mock.calls.map((call: unknown[]) => JSON.parse(call[0] as string));
	const begins = () => frames().filter((frame) => frame.type === "shareBegin");
	const aborts = () => frames().filter((frame) => frame.type === "shareAbort");

	// The share is staged in the first conversation and left unsent.
	await act(async () => {
		pick("First conversation").props.onPress();
		await settleMicrotasks();
	});
	await settle();
	expect(workspace().props.share).toMatchObject({ id: ID, path: FIRST });
	message({ type: "ready", capabilities: ["incomingShare", "incomingShareFiles"] }, FIRST);
	message({ type: "shareTarget", path: FIRST }, FIRST);
	await settle();
	reads().shift()?.();
	await settle();
	expect(frames()).toContainEqual({ type: "shareCommit", path: FIRST, id: ID });

	// iOS offers the still-pending share again after the person leaves the
	// first conversation, and they pick the second one.
	message({ type: "route", path: "/" }, "/");
	await settle();
	await act(async () => {
		for (const listener of harness.urlListeners) listener({ url: "evener-native://share" });
		await settleMicrotasks();
	});
	await act(async () => {
		pick("Second conversation").props.onPress();
		await settleMicrotasks();
	});
	await settle();
	expect(workspace().props.share).toMatchObject({ id: ID, path: SECOND });
	message({ type: "shareTarget", path: SECOND }, SECOND);
	await settle();
	expect(begins().map((frame) => frame.path)).toEqual([FIRST, SECOND]);
	expect(reads()).toHaveLength(1);

	// The first conversation is sent while the second is still reading the
	// file. Its receipt must not place the share: the second owns it now.
	message({ type: "sharePlaced", path: FIRST, id: ID }, FIRST);
	await settle();
	expect(aborts()).toEqual([]);
	expect(workspace().props.share).toMatchObject({ id: ID, path: SECOND });
	expect(await port.list()).toHaveLength(1);
	expect(port.fileUri?.(REL_PATH)).not.toBeNull();

	// The second conversation's stream finishes from the record that survived.
	reads().shift()?.();
	await settle();
	expect(frames()).toContainEqual({ type: "shareCommit", path: SECOND, id: ID });

	// A repeat delivery to the destination it already reached still streams
	// once, and that destination's own receipt retires the record.
	message({ type: "shareTarget", path: null, from: SECOND }, SECOND);
	message({ type: "shareTarget", path: SECOND }, SECOND);
	await settle();
	expect(begins()).toHaveLength(2);
	message({ type: "sharePlaced", path: SECOND, id: ID }, SECOND);
	await settle();
	expect(workspace().props.share).toBeUndefined();
	expect(await port.list()).toHaveLength(0);
	expect(port.fileUri?.(REL_PATH)).toBeNull();
});
