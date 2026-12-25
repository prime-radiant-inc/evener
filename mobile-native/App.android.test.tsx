// The app's root view. Gesture handlers (the Board's swipes, the long-press
// menu, the Session's title bar) only recognize touches inside a
// GestureHandlerRootView, so the app mounts one at its root, outside every
// provider and screen, and it fills the screen. The providers are inert
// here: ConnectionProvider reports its saved hubs still loading, so the
// tree under the root is the loading view.
import { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import type { ReactNode } from "react";
import { act } from "react-test-renderer";
import { afterEach, expect, it, vi } from "vitest";
import App from "./App.android";
import { LocationRepository } from "./src/location";
import { render, unmountMountedTrees } from "./src/renderNative.testkit";

vi.mock("react-native", async () => (await import("./src/renderNative.testkit")).nativeModuleMock());
vi.mock("react-native-gesture-handler", () => ({
	GestureHandlerRootView: "GestureHandlerRootView",
}));
vi.mock("react-native-gesture-handler/ReanimatedSwipeable", async () =>
	(await import("./src/renderNative.testkit")).gestureHandlerModuleMock(),
);
vi.mock("react-native-reanimated", async () => (await import("./src/renderNative.testkit")).reanimatedModuleMock());
vi.mock("react-native-safe-area-context", () => ({
	SafeAreaProvider: (props: { children?: ReactNode }) => props.children ?? null,
}));
// The other native edges App's imports reach. Only the loading view and an empty
// navigator render, so each factory returns just what its importers read, and
// vitest throws if anything reads another export.
vi.mock("react-native-enriched-markdown", () => ({}));
vi.mock("@react-navigation/elements", () => ({}));
// The container shows none of its screens; a test moves it with onStateChange.
const navigation = vi.hoisted(() => ({ onStateChange: (_state: unknown) => {} }));
vi.mock("@react-navigation/native", () => ({
	createNavigationContainerRef: () => ({ getRootState: () => undefined }),
	DarkTheme: {},
	DefaultTheme: {},
	NavigationContainer: (props: { onStateChange(state: unknown): void }) => {
		navigation.onStateChange = props.onStateChange;
		return null;
	},
}));
vi.mock("@react-navigation/native-stack", () => ({
	createNativeStackNavigator: () => ({ Navigator: "Navigator", Screen: "Screen", Group: "Group" }),
}));
vi.mock("expo", () => ({ requireOptionalNativeModule: () => null }));
vi.mock("expo-status-bar", () => ({ StatusBar: "StatusBar" }));
vi.mock("expo-camera", () => ({}));
vi.mock("expo-clipboard", () => ({}));
vi.mock("expo-crypto", () => ({ randomUUID: () => "app-root-uuid" }));
vi.mock("expo/fetch", () => ({}));
vi.mock("expo-sqlite", () => ({}));
// nativeLocation.ts takes the default export; the rest name Storage.
const disk = vi.hoisted(() => {
	const values = new Map<string, string>();
	const state = {
		full: false,
		writes: 0,
		values,
		storage: {
			getItemSync: (key: string) => values.get(key) ?? null,
			setItemSync(key: string, value: string) {
				state.writes += 1;
				if (state.full) throw new Error("database or disk is full");
				values.set(key, value);
			},
			removeItemSync: (key: string) => void values.delete(key),
		},
	};
	return state;
});
vi.mock("expo-sqlite/kv-store", () => ({ default: disk.storage, Storage: disk.storage }));
vi.mock("expo-file-system", () => ({}));
vi.mock("expo-image-manipulator", () => ({}));
vi.mock("expo-image-picker", () => ({}));
vi.mock("expo-secure-store", () => ({}));
vi.mock("expo-symbols", () => ({ SymbolView: "SymbolView" }));
vi.mock("expo-application", () => ({ nativeApplicationVersion: "0.1.0", nativeBuildVersion: "5" }));
vi.mock("expo-web-browser", () => ({}));
const connection = vi.hoisted(() => ({ value: { loading: true } as Record<string, unknown> }));
vi.mock("./src/ConnectionProvider", () => ({
	ConnectionProvider: (props: { children?: ReactNode }) => props.children ?? null,
	// The phone's saved hubs, which the alerts read to retire a removed hub's.
	useConnection: () => ({ profiles: [], ...connection.value }),
}));
const outbox = vi.hoisted(() => ({ bind: vi.fn() }));
vi.mock("./src/outbox/nativeOutboxFlush", () => ({ outboxFlush: outbox }));
vi.mock("./src/NativePreferencesProvider", () => ({
	NativePreferencesProvider: (props: { children?: ReactNode }) => props.children ?? null,
	useNativePreferences: () => ({ hubId: null, config: null }),
}));

// The keyboard controller reports the keyboard's frames to the screens
// that move with it (the Session's composer), so it wraps the whole app.
it("roots the whole app in a full-screen GestureHandlerRootView, under the keyboard controller", () => {
	const root = render(<App />).toJSON();
	expect(root).toMatchObject({
		type: "GestureHandlerRootView",
		props: { style: { flex: 1 } },
		children: [
			{
				type: "KeyboardProvider",
				children: [
					{
						type: "View",
						children: [{ type: "ActivityIndicator", props: { accessibilityLabel: "Loading saved hubs" } }],
					},
				],
			},
		],
	});
});

it("hands the outbox flush the active hub's client while it is ready, and nothing otherwise (ruling 17)", () => {
	const client = new FakeClient("ready");
	connection.value = { loading: true, activeProfile: { id: "hub-1" }, client, state: "ready" };
	const tree = render(<App />);
	expect(outbox.bind).toHaveBeenLastCalledWith("hub-1", client);
	connection.value = { loading: true, activeProfile: { id: "hub-1" }, client, state: "reconnecting" };
	act(() => tree.update(<App />));
	expect(outbox.bind).toHaveBeenLastCalledWith("hub-1", null);
	connection.value = { loading: true };
});

// The last place reopens after a restart (LocationRepository).
function openAppAt(hubId: string) {
	vi.useFakeTimers();
	connection.value = { loading: false, activeProfile: { id: hubId }, client: null, state: "closed" };
	const tree = render(<App />);
	return {
		tree,
		visit: (ref: string, hub = hubId) =>
			act(() =>
				navigation.onStateChange({
					index: 0,
					routes: [{ key: ref, name: "Conversation", params: { hubId: hub, ref, title: ref } }],
				}),
			),
		warnings: () => tree.root.findAll((node) => node.props.accessibilityRole === "alert").length,
		wait: (ms: number) =>
			act(() => {
				vi.advanceTimersByTime(ms);
			}),
	};
}

const savedRef = () => new LocationRepository(disk.storage).read(["hub-1", "hub-2"])?.conversation?.ref;

afterEach(() => {
	unmountMountedTrees();
	vi.useRealTimers();
	connection.value = { loading: true };
	disk.full = false;
	disk.writes = 0;
	disk.values.clear();
});

it("saves the place on screen by itself once storage works again, and takes the warning away", () => {
	disk.full = true;
	const app = openAppAt("hub-1");
	app.visit("ref-old");
	app.visit("ref-new");
	expect(app.warnings()).toBeGreaterThan(0);
	expect(savedRef()).toBeUndefined();

	disk.full = false;
	app.wait(1000);
	expect(app.warnings()).toBe(0);
	expect(savedRef()).toBe("ref-new");

	const { writes } = disk;
	app.wait(120_000);
	expect(disk.writes).toBe(writes);
});

it("waits longer after each refused save of the place, up to 30 seconds", () => {
	disk.full = true;
	const app = openAppAt("hub-1");
	app.visit("ref-1");
	for (const pause of [1000, 2000, 4000, 8000, 16_000, 30_000, 30_000]) {
		const { writes } = disk;
		app.wait(pause - 1);
		expect(disk.writes).toBe(writes);
		app.wait(1);
		expect(disk.writes).toBe(writes + 1);
	}
	expect(app.warnings()).toBeGreaterThan(0);
});

it("saves only the newly chosen hub's place after the hub changes, and nothing once the app is gone", () => {
	disk.full = true;
	const app = openAppAt("hub-1");
	app.visit("ref-1");
	connection.value = { ...connection.value, activeProfile: { id: "hub-2" } };
	act(() => app.tree.update(<App />));
	app.visit("ref-2", "hub-2");
	disk.full = false;
	app.wait(1000);
	expect(savedRef()).toBe("ref-2");

	disk.full = true;
	app.visit("ref-3", "hub-2");
	disk.full = false;
	const { writes } = disk;
	act(() => app.tree.unmount());
	vi.advanceTimersByTime(120_000);
	expect(disk.writes).toBe(writes);
	expect(savedRef()).toBe("ref-2");
});
