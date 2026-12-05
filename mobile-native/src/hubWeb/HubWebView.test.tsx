import type { NativeStackNavigationOptions } from "@react-navigation/native-stack";
import { act, type ReactTestRenderer } from "react-test-renderer";
import { expect, it, onTestFinished, vi } from "vitest";
import { DEFAULT_ALERT_PREFERENCES } from "../alerts/alertCenter";
import { AlertCenter, type HoldKind } from "../alerts/alertCenter";
import { AlertsContext } from "../alerts/alertsContext";
import { alertPreferences } from "../alerts/nativeAlertPreferences";
import { paletteFor } from "../design/tokens";
import { alertRequests, keyboard, pressable, render, settle, systemGlass } from "../renderNative.testkit";
import { createShareIntake } from "../share/shareIntake";
import { completeShare, pendingShares } from "../share/sharePayload";
import { share as payload, sharePort } from "../share/shareTestkit";
import { HubWebView } from "./HubWebView";
import { SHARE_FILE_CHUNK_CHARS } from "./shareFilePrep";
import type { HubTranscriptCacheBackend } from "./transcriptCacheBridge";

vi.mock("react-native", async () => (await import("../renderNative.testkit")).nativeModuleMock());
vi.mock("expo-file-system", () => ({ Paths: { appleSharedContainers: {} }, File: class {}, Directory: class {} }));
const native = vi.hoisted(() => ({
	focused: true,
	share: vi.fn(),
	insets: { left: 0, right: 0, top: 0, bottom: 34 },
	navigation: { setOptions: vi.fn<(options: NativeStackNavigationOptions) => void>() },
}));

/** The Duo edge rail's rendered controls, top to bottom: each control's
 * spoken label, SF Symbol, pressed state, badge text, and press handler. */
function edgeRailControls(tree: ReactTestRenderer) {
	const rail = tree.root.findByProps({ testID: "native-edge-rail" });
	return rail
		.findAll((node) => String(node.type) === "Pressable")
		.map((node) => {
			// Compose the control's resting style, then keep the fill it shows
			// when selected: the pressed wash, which must stay distinct from the
			// opaque rail group's inset fill.
			const style = typeof node.props.style === "function" ? node.props.style({ pressed: false }) : node.props.style;
			const entries = (Array.isArray(style) ? style : [style]).flat(Infinity);
			const fill = entries.find(
				(entry) => typeof entry === "object" && entry !== null && "backgroundColor" in entry,
			)?.backgroundColor;
			return {
				label: node.props.accessibilityLabel,
				icon: node.findByType("SymbolView" as never).props.name,
				selected: node.props.accessibilityState?.selected ?? false,
				badge: node.findAllByType("Text" as never)[0]?.props.children ?? null,
				fill,
				onPress: node.props.onPress,
			};
		});
}

function evaluateHubLoadProbe(
	tree: ReactTestRenderer,
	script: unknown,
	profile: { origin: string },
	rootMarker: boolean | null,
): void {
	if (typeof script !== "string") throw new Error("hub page probe missing");
	const view = tree.root.findByType("WebView" as never);
	const evaluate = new Function("document", "window", script) as (
		document: { getElementById(id: string): { hasAttribute(name: string): boolean } | null },
		window: { ReactNativeWebView: { postMessage(json: string): void } },
	) => void;
	evaluate(
		{
			getElementById: () => (rootMarker === null ? null : { hasAttribute: () => rootMarker }),
		},
		{
			ReactNativeWebView: {
				postMessage: (raw) => {
					const data = JSON.parse(raw);
					act(() =>
						view.props.onMessage({
							nativeEvent: { url: profile.origin + "/", data: JSON.stringify(data) },
						}),
					);
				},
			},
		},
	);
}

function cacheBackend(overrides: Partial<HubTranscriptCacheBackend> = {}): HubTranscriptCacheBackend {
	const unexpected = async (): Promise<never> => {
		throw new Error("unexpected cache operation");
	};
	return {
		readFence: unexpected,
		getSessionByRef: unexpected,
		putOutline: unexpected,
		getBodies: unexpected,
		putBodies: unexpected,
		deleteSessionsByRefs: unexpected,
		clear: unexpected,
		count: unexpected,
		...overrides,
	};
}

it("serves transcript cache requests from the trusted hub and drops partial chunks when the content process dies", async () => {
	const profile = { id: "trusted-hub", name: "Desk", origin: "https://desk.example" };
	const postMessage = vi.fn();
	const readFence = vi.fn(async (hubId: string, refs: readonly string[]) => ({
		clearEpoch: 4,
		refGenerations: Object.fromEntries(refs.map((ref) => [ref, 2])),
	}));
	const tree = render(
		<HubWebView
			profile={profile}
			token=""
			initialPath="/"
			onPath={vi.fn()}
			onHubMenu={vi.fn()}
			transcriptCacheBackend={cacheBackend({ readFence })}
		/>,
		{ createNodeMock: (node) => (node.type === "WebView" ? { postMessage } : null) },
	);
	const view = () => tree.root.findByType("WebView" as never);
	const message = (data: object) =>
		act(() => view().props.onMessage({ nativeEvent: { url: profile.origin + "/", data: JSON.stringify(data) } }));
	message({
		type: "transcriptCacheReq",
		docNonce: "doc-one",
		id: "req-1",
		op: "readFence",
		payload: { refs: ["session:one"] },
	});
	await settle();
	expect(readFence).toHaveBeenCalledWith(profile.id, ["session:one"]);
	const replies = () =>
		postMessage.mock.calls.map(([raw]) => JSON.parse(raw)).filter((data) => data.type === "transcriptCacheRes");
	expect(replies()).toEqual([
		{
			type: "transcriptCacheRes",
			docNonce: "doc-one",
			id: "req-1",
			ok: true,
			result: { clearEpoch: 4, refGenerations: { "session:one": 2 } },
		},
	]);

	const onMessage = view().props.onMessage as (event: { nativeEvent: { url: string; data: string } }) => void;
	const terminate = view().props.onContentProcessDidTerminate as () => void;
	const sendAfterTermination = (data: object) =>
		act(() => onMessage({ nativeEvent: { url: profile.origin + "/", data: JSON.stringify(data) } }));
	postMessage.mockClear();
	const chunk = {
		type: "transcriptCacheReqChunk",
		docNonce: "doc-two",
		id: "chunked",
		index: 0,
		total: 2,
		data: '{"op":"readFence","payload":{"refs":["session:two"]}}',
	};
	sendAfterTermination(chunk);
	act(terminate);
	sendAfterTermination({ ...chunk, index: 1, data: "" });
	await settle();
	expect(readFence).toHaveBeenCalledTimes(1);
	sendAfterTermination(chunk);
	await settle();
	expect(readFence).toHaveBeenCalledTimes(2);
	expect(readFence).toHaveBeenLastCalledWith(profile.id, ["session:two"]);
	act(() => tree.unmount());
});

it.each([false, true])("accepts the delivered launcher share once (WebKit has navigated: %s)", async (webNavigated) => {
	const profile = { id: "desk", name: "Desk", origin: "https://desk.example" };
	const share = { id: "file-id", path: "/new", hubId: profile.id, text: "shared-sentinel", createdAt: "" };
	const postMessage = vi.fn();
	const other = payload("other-file", 1);
	const port = sharePort([other, { ...share, createdAt: new Date(2).toISOString() }]);
	const offered = vi.fn();
	const intake = createShareIntake({ port, onShare: offered });
	const onSharePlaced = vi.fn(async (id: string) => {
		intake.forget(id);
		await intake.advance(id);
	});
	const workspace = (hubId?: string, initialPath = "/new") => (
		<HubWebView
			profile={profile}
			token=""
			initialPath={initialPath}
			onPath={vi.fn()}
			onHubMenu={vi.fn()}
			share={hubId ? { ...share, hubId } : undefined}
			onSharePlaced={onSharePlaced}
		/>
	);
	const tree = render(workspace("other", "/new?dir=%2Fwork"), {
		createNodeMock: (node) => (node.type === "WebView" ? { postMessage } : null),
	});
	const message = (payload: object, url = profile.origin + "/new") =>
		act(() =>
			tree.root.findByType("WebView" as never).props.onMessage({ nativeEvent: { url, data: JSON.stringify(payload) } }),
		);
	const target = { type: "shareTarget", path: share.path };
	const receipt = { type: "sharePlaced", path: share.path, id: share.id };
	const sent = () => postMessage.mock.calls.map(([raw]) => JSON.parse(raw)).filter((data) => data.type === "shareText");
	message({ type: "ready", capabilities: ["incomingShare", "needsYouNavigation"] });
	message(target, profile.origin + "/new?dir=%2Fwork");
	expect(sent()).toEqual([]);
	message({ type: "covered", active: true });
	act(() => tree.update(workspace(profile.id)));
	message(receipt);
	expect(onSharePlaced).not.toHaveBeenCalled();
	expect(sent()).toEqual([]);
	message({ type: "covered", active: false });
	expect(sent()).toEqual([{ type: "shareText", path: share.path, id: share.id, text: share.text }]);
	message(receipt, "https://other.example/new");
	message(receipt, profile.origin + "/s/local%3Astale");
	message({ ...receipt, id: "stale" });
	expect(onSharePlaced).not.toHaveBeenCalled();
	// The launcher can finish after another pane opens, with the intake
	// already holding a different file for the picker.
	const nextPath = "/s/local%3Aother";
	if (webNavigated) message({ type: "route", path: nextPath }, profile.origin + nextPath);
	native.focused = false;
	onTestFinished(() => {
		native.focused = true;
	});
	act(() => tree.update(workspace(undefined, nextPath)));
	await intake.offer();
	expect(offered).toHaveBeenCalledWith(other);
	message(receipt, profile.origin + (webNavigated ? nextPath : share.path));
	message(receipt, profile.origin + (webNavigated ? nextPath : share.path));
	expect(onSharePlaced.mock.calls).toEqual([[share.id, share.path]]);
	await onSharePlaced.mock.results[0]?.value;
	expect(await pendingShares(port)).toEqual([other]);
	expect(intake.busy).toBe(true);
	expect(offered).toHaveBeenCalledTimes(1);
});

it("reopens the selected session when an explicit share targets the current workspace URL", () => {
	const profile = { id: "desk", name: "Desk", origin: "https://desk.example" };
	const share = {
		id: "same-session-share",
		hubId: profile.id,
		path: "/s/local%3Aone",
		text: "shared-sentinel",
		createdAt: "",
	};
	const postMessage = vi.fn();
	const tree = render(
		<HubWebView
			profile={profile}
			token=""
			initialPath={share.path}
			onPath={vi.fn()}
			onHubMenu={vi.fn()}
			share={share}
		/>,
		{ createNodeMock: (node) => (node.type === "WebView" ? { postMessage } : null) },
	);
	const message = (data: object, url = profile.origin + share.path) =>
		act(() =>
			tree.root.findByType("WebView" as never).props.onMessage({ nativeEvent: { url, data: JSON.stringify(data) } }),
		);
	message({ type: "ready", capabilities: ["incomingShare", "needsYouNavigation"] });
	message({ type: "shareTarget", path: share.path });
	const sent = postMessage.mock.calls.map(([raw]) => JSON.parse(raw));
	expect(sent).toContainEqual({ type: "navigate", path: share.path });
	expect(sent).toContainEqual({ type: "shareText", path: share.path, id: share.id, text: share.text });
});

it("accepts a late conversation share receipt from its document only", () => {
	const profile = { id: "desk", name: "Desk", origin: "https://desk.example" };
	const share = {
		id: "late-session-share",
		hubId: profile.id,
		path: "/s/local%3Aone",
		text: "shared-sentinel",
		createdAt: "",
	};
	const onSharePlaced = vi.fn();
	const tree = render(
		<HubWebView
			profile={profile}
			token=""
			initialPath={share.path}
			onPath={vi.fn()}
			onHubMenu={vi.fn()}
			share={share}
			onSharePlaced={onSharePlaced}
		/>,
		{ createNodeMock: (node) => (node.type === "WebView" ? { postMessage: vi.fn() } : null) },
	);
	const view = () => tree.root.findByType("WebView" as never);
	const message = (data: object, path = share.path) =>
		act(() => view().props.onMessage({ nativeEvent: { url: profile.origin + path, data: JSON.stringify(data) } }));
	message({ type: "ready", capabilities: ["incomingShare"] });
	message({ type: "shareTarget", path: share.path });
	message({ type: "route", path: "/s/local%3Atwo" }, "/s/local%3Atwo");
	message({ type: "sharePlaced", path: share.path, id: "unrelated-id" }, "/s/local%3Atwo");
	message({ type: "sharePlaced", path: "/new", id: share.id }, "/s/local%3Atwo");
	expect(onSharePlaced).not.toHaveBeenCalled();
	message({ type: "sharePlaced", path: share.path, id: share.id }, "/s/local%3Atwo");
	expect(onSharePlaced).toHaveBeenCalledExactlyOnceWith(share.id, share.path);

	act(() => view().props.onLoadStart());
	message({ type: "sharePlaced", path: share.path, id: share.id }, "/s/local%3Atwo");
	expect(onSharePlaced).toHaveBeenCalledExactlyOnceWith(share.id, share.path);
	act(() => tree.unmount());
});

it("keeps a share pending for an older hub and retries delivery after reload discovers support", async () => {
	const profile = { id: "desk", name: "Desk", origin: "https://desk.example" };
	const share = {
		id: "pending-share",
		hubId: profile.id,
		path: "/new",
		text: "shared-sentinel",
		createdAt: new Date(1).toISOString(),
	};
	const port = sharePort([share]);
	const onSharePlaced = vi.fn();
	const postMessage = vi.fn();
	alertRequests.length = 0;
	const tree = render(
		<HubWebView
			profile={profile}
			token=""
			initialPath={share.path}
			onPath={vi.fn()}
			onHubMenu={vi.fn()}
			share={share}
			onSharePlaced={onSharePlaced}
		/>,
		{ createNodeMock: (node) => (node.type === "WebView" ? { postMessage, reload: vi.fn() } : null) },
	);
	const view = () => tree.root.findByType("WebView" as never);
	const message = (data: object) =>
		act(() =>
			view().props.onMessage({ nativeEvent: { url: profile.origin + share.path, data: JSON.stringify(data) } }),
		);
	message({ type: "ready" });
	expect(alertRequests).toHaveLength(1);
	alertRequests[0]?.buttons?.find((button) => button.style === "cancel")?.onPress?.();
	expect(onSharePlaced).not.toHaveBeenCalled();
	expect(postMessage.mock.calls.map(([raw]) => JSON.parse(raw))).not.toContainEqual(
		expect.objectContaining({ type: "shareText" }),
	);
	expect(await pendingShares(port)).toEqual([{ id: share.id, text: share.text, createdAt: share.createdAt }]);

	act(() => view().props.onLoadStart());
	message({ type: "ready", capabilities: ["incomingShare", "needsYouNavigation"] });
	message({ type: "shareTarget", path: share.path });
	expect(postMessage.mock.calls.map(([raw]) => JSON.parse(raw))).toContainEqual({
		type: "shareText",
		path: share.path,
		id: share.id,
		text: share.text,
	});
	act(() => tree.unmount());
});

it("identifies an unmarked workspace root after document load without consuming its share", async () => {
	const profile = { id: "desk", name: "Desk", origin: "https://desk.example" };
	const share = {
		id: "legacy-share",
		hubId: profile.id,
		path: "/new",
		text: "shared-sentinel",
		createdAt: new Date(1).toISOString(),
	};
	const port = sharePort([share]);
	const onSharePlaced = vi.fn();
	alertRequests.length = 0;
	const injectJavaScript = vi.fn();
	const postMessage = vi.fn();
	const tree = render(
		<HubWebView
			profile={profile}
			token=""
			initialPath={share.path}
			onPath={vi.fn()}
			onHubMenu={vi.fn()}
			share={share}
			onSharePlaced={onSharePlaced}
		/>,
		{ createNodeMock: (node) => (node.type === "WebView" ? { injectJavaScript, postMessage } : null) },
	);
	const view = () => tree.root.findByType("WebView" as never);
	act(() => view().props.onLoad({ nativeEvent: { url: profile.origin + "/" } }));
	expect(alertRequests).toHaveLength(0);
	evaluateHubLoadProbe(tree, injectJavaScript.mock.calls[0]?.[0], profile, false);
	expect(alertRequests).toHaveLength(1);
	act(() =>
		view().props.onMessage({ nativeEvent: { url: profile.origin + "/", data: JSON.stringify({ type: "ready" }) } }),
	);
	expect(alertRequests).toHaveLength(1);
	expect(onSharePlaced).not.toHaveBeenCalled();
	expect(await pendingShares(port)).toEqual([{ id: share.id, text: share.text, createdAt: share.createdAt }]);
	act(() => tree.unmount());
});

it("recognizes an unmarked workspace root for cold grouped alerts while keeping ordinary work quiet", () => {
	const profile = { id: "desk", name: "Desk", origin: "https://desk.example" };
	const postMessage = vi.fn();
	const injectJavaScript = vi.fn();
	const onPath = vi.fn();
	alertRequests.length = 0;
	const tree = render(
		<HubWebView profile={profile} token="" initialPath="/?attention=needs-you" onPath={onPath} onHubMenu={vi.fn()} />,
		{ createNodeMock: (node) => (node.type === "WebView" ? { postMessage, injectJavaScript } : null) },
	);
	const view = () => tree.root.findByType("WebView" as never);
	act(() => view().props.onLoad({ nativeEvent: { url: profile.origin + "/" } }));
	expect(alertRequests).toHaveLength(0);
	evaluateHubLoadProbe(tree, injectJavaScript.mock.calls[0]?.[0], profile, false);
	expect(alertRequests).toHaveLength(1);
	act(() =>
		view().props.onMessage({ nativeEvent: { url: profile.origin + "/", data: JSON.stringify({ type: "ready" }) } }),
	);
	expect(alertRequests).toHaveLength(1);
	expect(onPath).not.toHaveBeenCalled();
	expect(postMessage.mock.calls.map(([raw]) => JSON.parse(raw))).not.toContainEqual(
		expect.objectContaining({ type: "navigate", path: "/?attention=needs-you" }),
	);
	act(() => tree.unmount());

	alertRequests.length = 0;
	const ordinaryProbe = vi.fn();
	const ordinaryTree = render(
		<HubWebView profile={profile} token="" initialPath="/" onPath={vi.fn()} onHubMenu={vi.fn()} />,
		{ createNodeMock: (node) => (node.type === "WebView" ? { injectJavaScript: ordinaryProbe } : null) },
	);
	act(() =>
		ordinaryTree.root.findByType("WebView" as never).props.onLoad({ nativeEvent: { url: profile.origin + "/" } }),
	);
	evaluateHubLoadProbe(ordinaryTree, ordinaryProbe.mock.calls[0]?.[0], profile, false);
	expect(alertRequests).toHaveLength(0);
	act(() => ordinaryTree.unmount());
});

it("does not prompt a marked workspace while its capability handshake is delayed", () => {
	const profile = { id: "desk", name: "Desk", origin: "https://desk.example" };
	const share = {
		id: "slow-share",
		hubId: profile.id,
		path: "/new",
		text: "shared-sentinel",
		createdAt: new Date(1).toISOString(),
	};
	for (const rootMarker of [true, null]) {
		for (const initialPath of [share.path, "/?attention=needs-you"]) {
			alertRequests.length = 0;
			const injectJavaScript = vi.fn();
			const tree = render(
				<HubWebView
					profile={profile}
					token=""
					initialPath={initialPath}
					onPath={vi.fn()}
					onHubMenu={vi.fn()}
					share={initialPath === share.path ? share : undefined}
				/>,
				{ createNodeMock: (node) => (node.type === "WebView" ? { injectJavaScript } : null) },
			);
			act(() => tree.root.findByType("WebView" as never).props.onLoad({ nativeEvent: { url: profile.origin + "/" } }));
			evaluateHubLoadProbe(tree, injectJavaScript.mock.calls[0]?.[0], profile, rootMarker);
			expect(alertRequests).toHaveLength(0);
			act(() => tree.unmount());
		}
	}
});

it("preserves a cold Needs You request while an older hub reports its safe root route", () => {
	const profile = { id: "desk", name: "Desk", origin: "https://desk.example" };
	const onPath = vi.fn();
	const postMessage = vi.fn();
	alertRequests.length = 0;
	const tree = render(
		<HubWebView profile={profile} token="" initialPath="/?attention=needs-you" onPath={onPath} onHubMenu={vi.fn()} />,
		{ createNodeMock: (node) => (node.type === "WebView" ? { postMessage } : null) },
	);
	const view = () => tree.root.findByType("WebView" as never);
	const message = (data: object, url = profile.origin + "/") =>
		act(() => view().props.onMessage({ nativeEvent: { url, data: JSON.stringify(data) } }));
	message({ type: "route", path: "/" });
	message({ type: "ready" });
	expect(onPath).not.toHaveBeenCalled();
	expect(alertRequests).toHaveLength(1);
	alertRequests[0]?.buttons?.find((button) => button.style === "cancel")?.onPress?.();
	act(() => tree.update(<HubWebView profile={profile} token="" initialPath="/" onPath={onPath} onHubMenu={vi.fn()} />));
	act(() =>
		tree.update(
			<HubWebView profile={profile} token="" initialPath="/?attention=needs-you" onPath={onPath} onHubMenu={vi.fn()} />,
		),
	);
	expect(alertRequests).toHaveLength(2);
	expect(postMessage.mock.calls.map(([raw]) => JSON.parse(raw))).not.toContainEqual(
		expect.objectContaining({ type: "navigate", path: "/?attention=needs-you" }),
	);
	act(() => tree.unmount());
});

it("opens the cold Needs You request only after the hub handshake confirms support", () => {
	const profile = { id: "desk", name: "Desk", origin: "https://desk.example" };
	const postMessage = vi.fn();
	const tree = render(
		<HubWebView profile={profile} token="" initialPath="/?attention=needs-you" onPath={vi.fn()} onHubMenu={vi.fn()} />,
		{ createNodeMock: (node) => (node.type === "WebView" ? { postMessage } : null) },
	);
	const view = () => tree.root.findByType("WebView" as never);
	act(() =>
		view().props.onMessage({
			nativeEvent: {
				url: profile.origin + "/",
				data: JSON.stringify({ type: "ready", capabilities: ["needsYouNavigation"] }),
			},
		}),
	);
	expect(postMessage.mock.calls.map(([raw]) => JSON.parse(raw))).toContainEqual({
		type: "navigate",
		path: "/?attention=needs-you",
	});
	act(() => tree.unmount());
});
vi.mock("@react-navigation/native", () => ({
	useIsFocused: () => native.focused,
	useNavigation: () => native.navigation,
}));
vi.mock("react-native-safe-area-context", () => ({
	SafeAreaView: "SafeAreaView",
	useSafeAreaInsets: () => native.insets,
}));
vi.mock("../reader/shareDocumentNative", () => ({ shareSessionDocument: native.share }));
vi.mock("expo-status-bar", () => ({ StatusBar: "StatusBar" }));

it("reads and updates alert preferences through the trusted hub bridge", () => {
	const profile = { id: "desk", name: "Desk", origin: "https://desk.example" };
	const postMessage = vi.fn();
	alertPreferences().set(DEFAULT_ALERT_PREFERENCES);
	onTestFinished(() => alertPreferences().set(DEFAULT_ALERT_PREFERENCES));
	const tree = render(<HubWebView profile={profile} token="" initialPath="/" onPath={vi.fn()} onHubMenu={vi.fn()} />, {
		createNodeMock: (node) => (node.type === "WebView" ? { postMessage } : null),
	});
	const message = (data: object, url = profile.origin + "/") =>
		act(() =>
			tree.root.findByType("WebView" as never).props.onMessage({ nativeEvent: { url, data: JSON.stringify(data) } }),
		);
	const preferences = () => alertPreferences().getSnapshot();
	const replies = () => postMessage.mock.calls.map(([raw]) => JSON.parse(raw));

	message({ type: "getAlertPreferences" });
	expect(replies()).toEqual([{ type: "alertPreferences", preferences: DEFAULT_ALERT_PREFERENCES }]);

	message({ type: "setAlertPreference", key: "haptics", value: false });
	expect(preferences().haptics).toBe(false);
	expect(replies().at(-1)).toEqual({
		type: "alertPreferences",
		preferences: { ...DEFAULT_ALERT_PREFERENCES, haptics: false },
	});

	const current = preferences();
	const replyCount = replies().length;
	message({ type: "setAlertPreference", key: "unknown", value: false });
	message({ type: "setAlertPreference", key: "failures", value: "false" });
	message({ type: "getAlertPreferences" }, "https://untrusted.example/");
	expect(preferences()).toBe(current);
	expect(replies()).toHaveLength(replyCount);
	act(() => tree.unmount());
});

it("preserves a document's share name and releases workspace alert holds with their owners", async () => {
	const center = new AlertCenter({
		now: Date.now,
		setTimeout,
		clearTimeout: (timer) => clearTimeout(timer as ReturnType<typeof setTimeout>),
	});
	const held = new Set<HoldKind>();
	vi.spyOn(center, "hold").mockImplementation((kind) => {
		held.add(kind);
		return () => {
			held.delete(kind);
		};
	});
	const profile = { id: "desk", name: "Desk", origin: "https://desk.example" };
	const workspace = () => (
		<AlertsContext.Provider value={{ center, reportRoutes: vi.fn(), noticeFor: () => undefined }}>
			<HubWebView profile={profile} token="saved" initialPath="/" onPath={vi.fn()} onHubMenu={vi.fn()} />
		</AlertsContext.Provider>
	);
	const tree = render(workspace());
	onTestFinished(() => {
		native.focused = true;
	});
	const view = () => tree.root.findByType("WebView" as never);
	const message = (data: unknown) =>
		act(() => view().props.onMessage({ nativeEvent: { url: profile.origin + "/", data: JSON.stringify(data) } }));
	message({ type: "ready", capabilities: ["incomingShare", "needsYouNavigation"] });
	const target = { ref: "local:one", path: "/private/run/notes.txt", namePath: "notes.txt" };
	message({ type: "shareDocument", ...target });
	await settle();
	expect(native.share).toHaveBeenCalledWith({
		origin: profile.origin,
		token: "saved",
		sessionRef: target.ref,
		path: target.path,
		namePath: target.namePath,
	});
	message({ type: "readingDocument", active: true });
	message({ type: "covered", active: true });
	expect(held).toEqual(new Set(["quiet", "covered"]));
	message({ type: "covered", active: false });
	expect(held).toEqual(new Set(["quiet"]));
	native.focused = false;
	act(() => tree.update(workspace()));
	expect(held.size).toBe(0);
	native.focused = true;
	act(() => tree.update(workspace()));
	expect(held).toEqual(new Set(["quiet"]));
	message({ type: "editing", active: true });
	message({ type: "readingDocument", active: false });
	expect(held).toEqual(new Set(["quiet"]));
	message({ type: "editing", active: false });
	expect(held.size).toBe(0);
	message({ type: "covered", active: true });
	act(() => view().props.onLoadStart());
	message({ type: "ready" });
	expect(held.size).toBe(0);
});

it("routes an explicit Download through the native whole-file share, while the in-pane action stays Open in", async () => {
	const profile = { id: "desk", name: "Desk", origin: "https://desk.example" };
	const tree = render(
		<HubWebView profile={profile} token="saved" initialPath="/" onPath={vi.fn()} onHubMenu={vi.fn()} />,
	);
	onTestFinished(() => {
		act(() => tree.unmount());
	});
	const view = () => tree.root.findByType("WebView" as never);
	native.share.mockClear();
	act(() =>
		view().props.onShouldStartLoadWithRequest({
			url: profile.origin + "/doc/file?format=download&session=local%3Aone&path=docs%2Fchart.png",
			isTopFrame: true,
			navigationType: "click",
		}),
	);
	await settle();
	expect(native.share).toHaveBeenLastCalledWith({
		origin: profile.origin,
		token: "saved",
		sessionRef: "local:one",
		path: "docs/chart.png",
		namePath: "docs/chart.png",
		explicitDownload: true,
	});

	native.share.mockClear();
	act(() =>
		view().props.onShouldStartLoadWithRequest({
			url:
				profile.origin +
				"/doc/file?format=download&session=local%3Aone&path=uploads%2Freport-cfb8a6b9.csv&name=report.csv",
			isTopFrame: true,
			navigationType: "click",
		}),
	);
	await settle();
	expect(native.share).toHaveBeenLastCalledWith({
		origin: profile.origin,
		token: "saved",
		sessionRef: "local:one",
		path: "uploads/report-cfb8a6b9.csv",
		namePath: "report.csv",
		explicitDownload: true,
	});

	native.share.mockClear();
	act(() =>
		view().props.onMessage({
			nativeEvent: {
				url: profile.origin + "/",
				data: JSON.stringify({
					type: "shareDocument",
					ref: "local:one",
					path: "docs/chart.png",
					namePath: "chart.png",
				}),
			},
		}),
	);
	await settle();
	expect(native.share).toHaveBeenCalledWith({
		origin: profile.origin,
		token: "saved",
		sessionRef: "local:one",
		path: "docs/chart.png",
		namePath: "chart.png",
	});
});

it("routes the active native session controls back to their pane and gives the header back when it closes", async () => {
	const profile = { id: "e983b944-6ad8-408a-b80a-f004b6a00cf8", name: "Desk", origin: "https://desk.example" };
	const postMessage = vi.fn();
	systemGlass.available = true;
	onTestFinished(() => systemGlass.reset());
	const tree = render(
		<HubWebView profile={profile} token="hello" initialPath="/" onPath={vi.fn()} onHubMenu={vi.fn()} />,
		{ createNodeMock: (element) => (element.type === "WebView" ? { postMessage } : null) },
	);
	const view = tree.root.findByType("WebView" as never);
	const message = (payload: unknown) =>
		act(() =>
			view.props.onMessage({
				nativeEvent: { url: profile.origin + "/", data: JSON.stringify(payload) },
			}),
		);
	const publish = (header: unknown) => message({ type: "sessionHeader", header });
	const header = {
		id: "pane1",
		title: "Build notes",
		leading: "sessions",
		needsYou: 3,
		collapsed: false,
		height: 61,
	};
	publish(header);
	message({ type: "appearance", dark: true });
	await settle();
	message({ type: "ready" });
	expect(postMessage.mock.calls.map(([value]) => JSON.parse(value))).toEqual([
		{ type: "material", glass: true, edgeToolbar: false },
	]);
	postMessage.mockClear();
	expect(tree.root.findAllByType("GlassView" as never)).toHaveLength(2);
	expect(tree.root.findByProps({ accessibilityRole: "header" }).props.children).toBe(header.title);
	const mark = tree.root.findByProps({ testID: "native-topbar-mark" });
	expect(mark.props.accessibilityElementsHidden).toBe(true);
	expect(mark.props.importantForAccessibility).toBe("no-hide-descendants");
	expect(mark.parent?.children[0]).toBe(mark);
	const press = (label: string) => act(() => tree.root.findByProps({ accessibilityLabel: label }).props.onPress());
	const sessions = tree.root
		.findAllByType("Pressable" as never)
		.find((button) => button.props.accessibilityLabel.includes(String(header.needsYou)));
	expect(sessions).toBeDefined();
	act(() => sessions?.props.onPress());
	press("Search");
	press("Overview");
	publish({ ...header, leading: "back", collapsed: true, id: "pane2" });
	expect(tree.root.findAllByProps({ accessibilityRole: "header" })).toHaveLength(0);
	expect(tree.root.findAllByProps({ testID: "native-topbar-mark" })).toHaveLength(0);
	press("Back");
	expect(postMessage.mock.calls.map(([message]) => JSON.parse(message))).toEqual([
		...["sessions", "find", "overview"].map((action) => ({ type: "headerAction", id: header.id, action })),
		{ type: "headerAction", id: "pane2", action: "back" },
	]);
	act(() => systemGlass.setReduceTransparency(true));
	expect(tree.root.findAllByType("GlassView" as never)).toHaveLength(0);
	expect(JSON.parse(postMessage.mock.lastCall?.[0])).toEqual({ type: "material", glass: false, edgeToolbar: false });
	publish(null);
	expect(tree.root.findAllByProps({ accessibilityLabel: "Back" })).toHaveLength(0);
	const frame = { x: 100, y: 360, width: 44, height: 44 };
	message({ type: "createButton", id: "board", frame });
	expect(JSON.parse(postMessage.mock.lastCall?.[0])).toEqual({ type: "createButtonShown", id: "board" });
	postMessage.mockClear();
	message({ type: "createButton", id: "board", frame: { ...frame, x: frame.x + 3 } });
	expect(postMessage.mock.calls.map(([value]) => JSON.parse(value))).toEqual([
		{ type: "createButtonShown", id: "board" },
	]);
	const create = tree.root.findByProps({ testID: "workspace-new-session" });
	act(() => create.props.onPress());
	expect(JSON.parse(postMessage.mock.lastCall?.[0])).toEqual({ type: "createSession", id: "board" });
	message({ type: "createButton", id: "old-drawer", frame: null });
	expect(tree.root.findByProps({ testID: "workspace-new-session" })).toBeTruthy();
	message({ type: "createButton", id: "board", frame: null });
	expect(tree.root.findAllByProps({ testID: "workspace-new-session" })).toHaveLength(0);
	const statusBar = () => tree.root.findByType("StatusBar" as never).props.style;
	const inset = () => tree.root.findByType("SafeAreaView" as never).props.style.backgroundColor;
	expect(statusBar()).toBe("light");
	expect(inset()).toBe(paletteFor("dark").surface);
	message({ type: "appearance", dark: false });
	expect(statusBar()).toBe("dark");
	expect(inset()).toBe(paletteFor("light").surface);
	native.insets.right = 84;
	onTestFinished(() => {
		native.insets.left = 0;
		native.insets.right = 0;
	});
	publish({ ...header, leading: null });
	expect(JSON.parse(postMessage.mock.lastCall?.[0])).toEqual({ type: "material", glass: false, edgeToolbar: true });
	const rail = () => edgeRailControls(tree);
	expect(rail().map((control) => control.label)).toEqual(["Search", "Overview"]);
	expect(tree.root.findAllByProps({ accessibilityRole: "header" })).toHaveLength(0);
	for (const control of rail()) act(() => control.onPress());
	expect(postMessage.mock.calls.slice(-2).map(([value]) => JSON.parse(value))).toEqual([
		{ type: "headerAction", id: header.id, action: "find" },
		{ type: "headerAction", id: header.id, action: "overview" },
	]);
	publish(header);
	expect(rail().map((control) => control.label)).toEqual([
		"Search",
		"Overview",
		`Sessions, ${header.needsYou} need you`,
	]);
	expect(rail()[2].badge).toBe(String(header.needsYou));
	// A closed toggle carries its pressed state but no fill, so it reads as
	// part of the group until it is the open surface.
	expect(rail()[2].fill).toBeUndefined();
	publish(null);
	message({ type: "sessionsToolbar", id: "list", mode: "list" });
	message({ type: "sessionsToolbar", id: "previous-list", mode: null });
	expect(rail().map((control) => control.label)).toEqual([
		"New session",
		"Hubs on this iPhone",
		"Settings",
		"Sessions",
	]);
	// The selected Sessions toggle carries the pressed wash, which stays
	// visible against the opaque group's own inset fill; a momentary action
	// like New session carries no fill at all.
	expect(rail()[3].fill).toBe(paletteFor("light").pressed);
	expect(rail()[0].fill).toBeUndefined();
	postMessage.mockClear();
	for (const control of rail()) act(() => control.onPress());
	expect(postMessage.mock.calls.map(([value]) => JSON.parse(value))).toEqual([
		{ type: "sessionsAction", id: "list", action: "newSession" },
		{ type: "sessionsAction", id: "list", action: "hubs" },
		{ type: "sessionsAction", id: "list", action: "settings" },
		{ type: "sessionsAction", id: "list", action: "close" },
	]);
	message({ type: "sessionsToolbar", id: "list", mode: "launcher", search: true });
	postMessage.mockClear();
	for (const control of rail()) act(() => control.onPress());
	expect(postMessage.mock.calls.map(([value]) => JSON.parse(value))).toEqual([
		{ type: "sessionsAction", id: "list", action: "search" },
		{ type: "sessionsAction", id: "list", action: "open" },
	]);
	for (const destination of ["open", "board", null]) {
		message({
			type: "sessionsToolbar",
			id: "pane",
			mode: "navigation",
			back: true,
			destination,
			needsYou: 2,
			search: true,
		});
		const slots = rail();
		if (destination) expect(slots[slots.length - 1].badge).toBe("2");
		postMessage.mockClear();
		for (const control of slots) act(() => control.onPress());
		expect(postMessage.mock.calls.map(([value]) => JSON.parse(value))).toEqual(
			["back", "search", ...(destination ? [destination] : [])].map((action) => ({
				type: "sessionsAction",
				id: "pane",
				action,
			})),
		);
	}
	message({ type: "sessionsToolbar", id: "pane", mode: null });
	expect(tree.root.findAllByProps({ testID: "native-edge-rail" })).toHaveLength(0);
	native.insets.left = native.insets.right;
	publish({ ...header, leading: "back" });
	expect(JSON.parse(postMessage.mock.lastCall?.[0])).toEqual({ type: "material", glass: false, edgeToolbar: false });
	expect(tree.root.findAllByProps({ testID: "native-edge-rail" })).toHaveLength(0);
	expect(tree.root.findByProps({ accessibilityRole: "header" }).props.children).toBe(header.title);
	expect(tree.root.findByProps({ accessibilityLabel: "Back" })).toBeDefined();
	act(() => view.props.onLoadStart());
	expect(tree.root.findAllByProps({ accessibilityRole: "header" })).toHaveLength(0);
	expect(tree.root.findAllByType("StatusBar" as never)).toHaveLength(0);
});

it("rides the needs-you count on the control's top-right corner like the web top bar's badge", async () => {
	const profile = { id: "corner-badge", name: "Desk", origin: "https://desk.example" };
	const postMessage = vi.fn();
	const tree = render(
		<HubWebView profile={profile} token="hello" initialPath="/" onPath={vi.fn()} onHubMenu={vi.fn()} />,
		{ createNodeMock: (element) => (element.type === "WebView" ? { postMessage } : null) },
	);
	const view = tree.root.findByType("WebView" as never);
	const message = (payload: unknown) =>
		act(() =>
			view.props.onMessage({
				nativeEvent: { url: profile.origin + "/", data: JSON.stringify(payload) },
			}),
		);
	const publish = (header: unknown) => message({ type: "sessionHeader", header });
	const header = {
		id: "pane1",
		title: "Build notes",
		leading: "sessions",
		needsYou: 3,
		collapsed: false,
		height: 61,
	};
	publish(header);
	await settle();
	const control = pressable(tree, "Sessions, 3 need you");
	expect(control).toBeDefined();
	const badge = control?.findAllByType("Text" as never)[0];
	// The web IconButton anchors its badge to the button's own frame
	// (iconbutton.module.css .badgedButton): a 20px capsule overhanging the
	// corner of the 44px tap floor by 4px, its display capped at 99+ while
	// the spoken label keeps the real count. Anchoring to the glyph's own
	// box instead would bury the 19pt symbol under the 20pt badge.
	expect(String(badge?.parent?.type)).toBe("Pressable");
	expect(badge?.props.style).toMatchObject(
		expect.arrayContaining([
			expect.objectContaining({ position: "absolute", top: -4, right: -4, minWidth: 20, height: 20 }),
		]),
	);
	publish({ ...header, needsYou: 0 });
	expect(pressable(tree, "Sessions")?.findAllByType("Text" as never)).toHaveLength(0);
	publish({ ...header, needsYou: 120 });
	const capped = pressable(tree, "Sessions, 120 need you");
	expect(capped?.findAllByType("Text" as never)[0]?.props.children).toBe("99+");
});

it("anchors the Duo edge rail beside the reader with the Home Screen gutter's slot order", () => {
	native.insets.right = 84;
	// A bottom safe-area inset, as a folded Duo reports one: resting, the
	// rail must clear the home-indicator band the way the Home Screen rail
	// reads --dock-clearance, not just the gutter's own spacing.
	native.insets.bottom = 21;
	onTestFinished(() => {
		native.insets.left = 0;
		native.insets.right = 0;
		native.insets.bottom = 34;
	});
	const profile = { id: "duo-edge", name: "Desk", origin: "https://desk.example" };
	const postMessage = vi.fn();
	const tree = render(
		<HubWebView profile={profile} token="hello" initialPath="/" onPath={vi.fn()} onHubMenu={vi.fn()} />,
		{ createNodeMock: (element) => (element.type === "WebView" ? { postMessage } : null) },
	);
	const view = tree.root.findByType("WebView" as never);
	expect(String(view.props.applicationNameForUserAgent).split(/\s+/)).toContain("EvenerSessionsToolbar/1");
	expect(String(view.props.applicationNameForUserAgent).split(/\s+/)).not.toContain("EvenerSessionsToolbar/2");
	const message = (payload: unknown) =>
		act(() =>
			view.props.onMessage({
				nativeEvent: { url: profile.origin + "/", data: JSON.stringify(payload) },
			}),
		);
	const railControls = () => edgeRailControls(tree);
	const labels = () => railControls().map((control) => control.label);
	const icons = () => railControls().map((control) => control.icon);

	// The rail owns the reserved edge, bottom-anchored like the Home Screen
	// gutter, and the system navigation bar renders nothing in edge mode.
	native.navigation.setOptions.mockClear();
	message({
		type: "sessionHeader",
		header: {
			id: "sess-1",
			title: "Session",
			leading: "sessions",
			back: true,
			needsYou: 2,
			collapsed: false,
			height: 58,
		},
	});
	const rail = tree.root.findByProps({ testID: "native-edge-rail" });
	// The rail sits under the safe-area host, not the padded content view, so
	// its absolute left/right: 0 lands in the reserved side gutter itself (its
	// first parent is the EdgeSessionToolbar component that renders it).
	expect(String(rail.parent?.parent?.type)).toBe("SafeAreaView");
	// The rail's resting offset: the gutter's own 12 (--space-3) above the
	// 21pt home-indicator clearance.
	expect(rail.props.style).toMatchObject(
		expect.arrayContaining([
			expect.objectContaining({ position: "absolute", alignItems: "center" }),
			expect.objectContaining({ right: 0 }),
			expect.objectContaining({ width: 84, bottom: 33 }),
		]),
	);
	expect(native.navigation.setOptions).not.toHaveBeenCalled();

	// 1. conversation: Back, Search, Overview above the bottom-most Sessions slot
	expect(labels()).toEqual(["Back", "Search", "Overview", "Sessions, 2 need you"]);
	expect(icons()).toEqual(["chevron.backward", "magnifyingglass", "sidebar.trailing", "sidebar.leading"]);
	postMessage.mockClear();
	const back = railControls()[0];
	if (back.label !== "Back") throw new Error("Missing conversation Back");
	act(() => back.onPress());
	expect(postMessage.mock.calls.map(([raw]) => JSON.parse(raw))).toEqual([
		{ type: "headerAction", id: "sess-1", action: "back" },
	]);

	// 1b. conversation without a return destination keeps three slots
	message({
		type: "sessionHeader",
		header: { id: "sess-1", title: "Session", leading: "sessions", needsYou: 2, collapsed: false, height: 58 },
	});
	expect(labels()).toEqual(["Search", "Overview", "Sessions, 2 need you"]);

	// 2. launcher: released hubs omit search; current hubs advertise search: true
	message({ type: "sessionHeader", header: null });
	message({ type: "sessionsToolbar", id: "launch-old", mode: "launcher" });
	expect(labels()).toEqual(["Sessions"]);
	message({ type: "sessionsToolbar", id: "launch-1", mode: "launcher", search: true });
	expect(labels()).toEqual(["Search", "Sessions"]);
	expect(icons()).toEqual(["magnifyingglass", "sidebar.leading"]);
	postMessage.mockClear();
	for (const control of railControls()) act(() => control.onPress());
	expect(postMessage.mock.calls.map(([raw]) => JSON.parse(raw))).toEqual([
		{ type: "sessionsAction", id: "launch-1", action: "search" },
		{ type: "sessionsAction", id: "launch-1", action: "open" },
	]);

	// 3. drawer: New session, Hubs, Settings above the pressed Sessions slot
	message({ type: "sessionsToolbar", id: "list-1", mode: "list" });
	expect(labels()).toEqual(["New session", "Hubs on this iPhone", "Settings", "Sessions"]);
	expect(icons()).toEqual(["plus", "server.rack", "gearshape", "sidebar.leading"]);
	expect(railControls().map((control) => control.selected)).toEqual([false, false, false, true]);
	postMessage.mockClear();
	for (const control of railControls()) act(() => control.onPress());
	expect(postMessage.mock.calls.map(([raw]) => JSON.parse(raw))).toEqual([
		{ type: "sessionsAction", id: "list-1", action: "newSession" },
		{ type: "sessionsAction", id: "list-1", action: "hubs" },
		{ type: "sessionsAction", id: "list-1", action: "settings" },
		{ type: "sessionsAction", id: "list-1", action: "close" },
	]);

	// 4. navigation: Back, Search above the destination slot; the destination carries the badge
	message({ type: "sessionsToolbar", id: "nav-old", mode: "navigation", back: true, destination: "open", needsYou: 1 });
	expect(labels()).toEqual(["Back", "Sessions, 1 needs you"]);
	message({
		type: "sessionsToolbar",
		id: "nav-1",
		mode: "navigation",
		back: true,
		destination: "open",
		needsYou: 1,
		search: true,
	});
	expect(labels()).toEqual(["Back", "Search", "Sessions, 1 needs you"]);
	expect(railControls()[2].badge).toBe("1");
	message({
		type: "sessionsToolbar",
		id: "nav-2",
		mode: "navigation",
		back: false,
		destination: "board",
		needsYou: 0,
		search: true,
	});
	expect(labels()).toEqual(["Search", "Board"]);

	// 5. overview: the pressed Overview toggle stacked above the bottom-most Sessions slot
	message({ type: "sessionsToolbar", id: "ov-1", mode: "overview", needsYou: 3 });
	expect(labels()).toEqual(["Overview", "Sessions, 3 need you"]);
	expect(icons()).toEqual(["sidebar.trailing", "sidebar.leading"]);
	expect(railControls()[0].selected).toBe(true);
	expect(railControls()[1].badge).toBe("3");
	postMessage.mockClear();
	for (const control of railControls()) act(() => control.onPress());
	expect(postMessage.mock.calls.map(([raw]) => JSON.parse(raw))).toEqual([
		{ type: "sessionsAction", id: "ov-1", action: "close" },
		{ type: "sessionsAction", id: "ov-1", action: "sessions" },
	]);

	// Invalid overview payloads are ignored without disturbing the active overview toolbar.
	message({ type: "sessionsToolbar", id: "ov-bad", mode: "overview", needsYou: -1 });
	message({ type: "sessionsToolbar", id: "ov-bad", mode: "overview", needsYou: "2" });
	expect(labels()).toEqual(["Overview", "Sessions, 3 need you"]);

	// The rail lifts clear of the software keyboard, the way the Home Screen
	// gutter lifts by its keyboard inset, and anchors the same slots on a
	// left-reserved edge.
	message({ type: "sessionsToolbar", id: "ov-1", mode: "overview", needsYou: 3 });
	const railBottom = () => {
		const style = tree.root.findByProps({ testID: "native-edge-rail" }).props.style as {
			width?: number;
			bottom?: number;
		}[];
		return style.find((entry) => entry?.width !== undefined)?.bottom;
	};
	// Resting, the rail clears the home-indicator band: 12 + the 21pt
	// inset. While typing, the keyboard's lift replaces the band, the way
	// --dock-clearance yields to the keyboard it covers. A keyboard shorter
	// than the band still leaves the rail above it: both share one max().
	expect(railBottom()).toBe(33);
	act(() => keyboard.show(291));
	expect(railBottom()).toBe(303);
	act(() => keyboard.show(13));
	expect(railBottom()).toBe(33);
	act(() => keyboard.hide());
	expect(railBottom()).toBe(33);
	onTestFinished(() => keyboard.reset());
	native.insets.right = 0;
	native.insets.left = 84;
	message({ type: "sessionsToolbar", id: "ov-2", mode: "overview", needsYou: 3 });
	expect(tree.root.findByProps({ testID: "native-edge-rail" }).props.style).toMatchObject(
		expect.arrayContaining([expect.objectContaining({ left: 0 })]),
	);

	// Clearing overview withdraws the rail.
	message({ type: "sessionsToolbar", id: "ov-2", mode: null });
	expect(tree.root.findAllByProps({ testID: "native-edge-rail" })).toHaveLength(0);
	act(() => tree.unmount());
});

it("opens native controls only from the paired app and returns to its session after a failed load", () => {
	const profile = { id: "e983b944-6ad8-408a-b80a-f004b6a00cf8", name: "Desk", origin: "https://desk.example" };
	const onHubMenu = vi.fn();
	const onPath = vi.fn();
	const path = "/s/desk%3Aone";
	const tree = render(
		<HubWebView profile={profile} token="hello" initialPath="/" onPath={onPath} onHubMenu={onHubMenu} />,
	);
	const view = () => tree.root.findByType("WebView" as never);
	const message = (url: string, value: unknown) => {
		act(() => view().props.onMessage({ nativeEvent: { url, data: JSON.stringify(value) } }));
	};
	message(profile.origin + "/doc/file", { type: "hubMenu" });
	message("https://elsewhere.example/", { type: "hubMenu" });
	expect(onHubMenu).not.toHaveBeenCalled();
	message(profile.origin + "/", { type: "hubMenu" });
	expect(onHubMenu).toHaveBeenCalledOnce();
	message(profile.origin + "/", { type: "route", path });
	expect(onPath).toHaveBeenCalledWith(path);
	act(() => view().props.onError());
	expect(tree.root.findAllByType("WebView" as never)).toHaveLength(0);
	act(() => tree.root.findByProps({ accessibilityLabel: "Try again" }).props.onPress());
	expect(view().props.source).toMatchObject({ uri: profile.origin + path, websiteDataStoreIdentifier: profile.id });
	act(() => view().props.onError());
	const alertPath = "/s/desk%3Atwo";
	act(() =>
		tree.update(
			<HubWebView profile={profile} token="hello" initialPath={alertPath} onPath={onPath} onHubMenu={onHubMenu} />,
		),
	);
	act(() => tree.root.findByProps({ accessibilityLabel: "Try again" }).props.onPress());
	expect(view().props.source.uri).toBe(profile.origin + alertPath);
	act(() => tree.unmount());
});

it.each([
	{ sessionRef: "local:one", documentPath: "/s/local%3Aone", delivered: true },
	{ sessionRef: undefined, documentPath: "/s/local%3Aone", delivered: true },
	{ sessionRef: "local:one", documentPath: "/s/local%3Aother", delivered: false },
])(
	"fences a startup edge action to its document and pane ($documentPath, $sessionRef)",
	({ sessionRef, documentPath, delivered }) => {
		native.insets.right = 84;
		onTestFinished(() => {
			native.insets.right = 0;
		});
		const profile = { id: "desk", name: "Desk", origin: "https://desk.example" };
		const postMessage = vi.fn();
		const workspace = (path: string) => (
			<HubWebView profile={profile} initialPath={path} token="saved" onPath={vi.fn()} onHubMenu={vi.fn()} />
		);
		const first = "/s/local%3Aone";
		const tree = render(workspace(first), { createNodeMock: (e) => (e.type === "WebView" ? { postMessage } : null) });
		const restoreControls = () => edgeRailControls(tree);
		if (restoreControls()[0]?.label !== "Search") throw new Error("Missing restore action");
		act(() => restoreControls()[0].onPress());
		expect(postMessage).not.toHaveBeenCalled();
		act(() =>
			tree.root.findByType("WebView" as never).props.onMessage({
				nativeEvent: { url: profile.origin + first, data: JSON.stringify({ type: "ready" }) },
			}),
		);
		const publish = () =>
			act(() =>
				tree.root.findByType("WebView" as never).props.onMessage({
					nativeEvent: {
						url: profile.origin + documentPath,
						data: JSON.stringify({
							type: "sessionHeader",
							header: {
								id: "pane",
								sessionRef,
								leading: null,
								needsYou: 0,
								title: "Trail",
								height: 47,
								collapsed: false,
							},
						}),
					},
				}),
			);
		publish();
		publish();
		const actions = () =>
			postMessage.mock.calls.map(([data]) => JSON.parse(data)).filter(({ type }) => type === "headerAction");
		expect(actions()).toEqual(delivered ? [{ type: "headerAction", action: "find", id: "pane" }] : []);
		act(() => tree.unmount());
		const second = render(workspace(first), { createNodeMock: (e) => (e.type === "WebView" ? { postMessage } : null) });
		const early = edgeRailControls(second);
		if (early[1]?.label !== "Overview") throw new Error("Missing restore action");
		act(() => early[1].onPress());
		act(() => second.update(workspace("/s/local%3Atwo")));
		expect(second.root.findAllByProps({ testID: "native-edge-rail" })).toHaveLength(0);
		act(() => second.unmount());
		expect(actions()).toHaveLength(delivered ? 1 : 0);
	},
);

it("streams a file-bearing share in chunks and completes it only after placement", async () => {
	const profile = { id: "desk", name: "Desk", origin: "https://desk.example" };
	const share = {
		id: "files-share",
		hubId: profile.id,
		path: "/new",
		text: "shared-sentinel",
		createdAt: new Date(1).toISOString(),
		files: [
			{ relPath: "share-files/files-share/a.txt", name: "a.txt", mediaType: "text/plain", size: 3 },
			{ relPath: "share-files/files-share/b.txt", name: "b.txt", mediaType: "text/plain", size: 9 },
		],
	};
	const big = "A".repeat(SHARE_FILE_CHUNK_CHARS + 4);
	const port = sharePort([share], {
		"share-files/files-share/a.txt": "aGk=",
		"share-files/files-share/b.txt": big,
	});
	const onSharePlaced = vi.fn(async (id: string) => {
		await completeShare(port, id);
	});
	const postMessage = vi.fn();
	const tree = render(
		<HubWebView
			profile={profile}
			token=""
			initialPath={share.path}
			onPath={vi.fn()}
			onHubMenu={vi.fn()}
			share={share}
			onSharePlaced={onSharePlaced}
			sharePort={port}
		/>,
		{ createNodeMock: (node) => (node.type === "WebView" ? { postMessage } : null) },
	);
	const view = () => tree.root.findByType("WebView" as never);
	const message = (data: object, path = share.path) =>
		act(() => view().props.onMessage({ nativeEvent: { url: profile.origin + path, data: JSON.stringify(data) } }));
	const frames = () => postMessage.mock.calls.map(([raw]) => JSON.parse(raw));
	message({ type: "ready", capabilities: ["incomingShare", "incomingShareFiles"] });
	message({ type: "shareTarget", path: share.path });
	await settle();
	expect(frames()).toContainEqual({
		type: "shareBegin",
		path: share.path,
		id: share.id,
		text: share.text,
		fileCount: 2,
	});
	expect(frames().filter((frame) => frame.type === "shareFileChunk" && frame.index === 0)).toEqual([
		{
			type: "shareFileChunk",
			path: share.path,
			id: share.id,
			index: 0,
			chunkIndex: 0,
			chunkCount: 1,
			name: "a.txt",
			mediaType: "text/plain",
			data: "aGk=",
		},
	]);
	expect(frames().filter((frame) => frame.type === "shareFileChunk" && frame.index === 1)).toEqual([
		{
			type: "shareFileChunk",
			path: share.path,
			id: share.id,
			index: 1,
			chunkIndex: 0,
			chunkCount: 2,
			name: "b.txt",
			mediaType: "text/plain",
			data: big.slice(0, SHARE_FILE_CHUNK_CHARS),
		},
		{
			type: "shareFileChunk",
			path: share.path,
			id: share.id,
			index: 1,
			chunkIndex: 1,
			chunkCount: 2,
			name: "b.txt",
			mediaType: "text/plain",
			data: big.slice(SHARE_FILE_CHUNK_CHARS),
		},
	]);
	expect(frames()).toContainEqual({ type: "shareCommit", path: share.path, id: share.id });
	expect(onSharePlaced).not.toHaveBeenCalled();
	expect((await pendingShares(port)).map((pending) => pending.id)).toEqual([share.id]);

	// The composer can finish after moving inside the WebKit document. A file
	// share's receipt stays valid for that document until it is placed.
	message({ type: "sharePlaced", path: share.path, id: share.id }, "/s/local%3Aafter");
	await settle();
	expect(onSharePlaced).toHaveBeenCalledExactlyOnceWith(share.id, share.path);
	expect(await pendingShares(port)).toEqual([]);
	expect(port.fileUri?.("share-files/files-share/a.txt")).toBeNull();
	expect(port.fileUri?.("share-files/files-share/b.txt")).toBeNull();
	act(() => tree.unmount());
});

it("streams a file-bearing share again for a different conversation and once there", async () => {
	const profile = { id: "desk", name: "Desk", origin: "https://desk.example" };
	const staged = {
		id: "retargeted-files",
		hubId: profile.id,
		path: "/s/local%3Aone",
		text: "shared-sentinel",
		createdAt: new Date(1).toISOString(),
		files: [{ relPath: "share-files/retargeted-files/a.txt", name: "a.txt", mediaType: "text/plain", size: 3 }],
	};
	const port = sharePort([staged], { "share-files/retargeted-files/a.txt": "aGk=" });
	const onSharePlaced = vi.fn();
	const postMessage = vi.fn();
	const workspace = (path: string) => (
		<HubWebView
			profile={profile}
			token=""
			initialPath={path}
			onPath={vi.fn()}
			onHubMenu={vi.fn()}
			share={{ ...staged, path }}
			onSharePlaced={onSharePlaced}
			sharePort={port}
		/>
	);
	const tree = render(workspace(staged.path), {
		createNodeMock: (node) => (node.type === "WebView" ? { postMessage } : null),
	});
	const view = () => tree.root.findByType("WebView" as never);
	const message = (data: object, path: string) =>
		act(() => view().props.onMessage({ nativeEvent: { url: profile.origin + path, data: JSON.stringify(data) } }));
	const frames = () => postMessage.mock.calls.map(([raw]) => JSON.parse(raw));
	const begins = () => frames().filter((frame) => frame.type === "shareBegin");

	message({ type: "ready", capabilities: ["incomingShare", "incomingShareFiles"] }, staged.path);
	message({ type: "shareTarget", path: staged.path }, staged.path);
	await settle();
	expect(begins()).toEqual([{ type: "shareBegin", path: staged.path, id: staged.id, text: staged.text, fileCount: 1 }]);

	// The person leaves the staged conversation unsent, which is what keeps a
	// file share unacknowledged. iOS offers the still-pending share again in
	// this document, and they pick another conversation instead.
	const conversation = "/s/local%3Atwo";
	act(() => tree.update(workspace(conversation)));
	message({ type: "shareTarget", path: conversation }, conversation);
	await settle();
	expect(begins().map((frame) => frame.path)).toEqual([staged.path, conversation]);
	expect(frames()).toContainEqual({ type: "shareCommit", path: conversation, id: staged.id });

	// A repeat delivery of that share to the conversation it already reached
	// still needs no second stream.
	message({ type: "shareTarget", path: null, from: conversation }, conversation);
	message({ type: "shareTarget", path: conversation }, conversation);
	await settle();
	expect(begins()).toHaveLength(2);

	// Placing it in the second conversation retires only that delivery: the
	// first conversation keeps its files and needs no second stream.
	message({ type: "sharePlaced", path: conversation, id: staged.id }, conversation);
	await settle();
	expect(onSharePlaced).toHaveBeenCalledExactlyOnceWith(staged.id, conversation);
	message({ type: "shareTarget", path: null, from: conversation }, conversation);
	message({ type: "shareTarget", path: conversation }, conversation);
	await settle();
	expect(begins()).toHaveLength(3);
	message({ type: "shareTarget", path: null, from: staged.path }, staged.path);
	message({ type: "shareTarget", path: staged.path }, staged.path);
	await settle();
	expect(begins()).toHaveLength(3);
	act(() => tree.unmount());
});

it("leaves a file-bearing share pending on a hub without file support and still delivers text", async () => {
	const profile = { id: "desk", name: "Desk", origin: "https://desk.example" };
	const share = {
		id: "files-old",
		hubId: profile.id,
		path: "/new",
		text: "shared-sentinel",
		createdAt: new Date(1).toISOString(),
		files: [{ relPath: "share-files/files-old/a.txt", name: "a.txt", mediaType: "text/plain", size: 3 }],
	};
	const port = sharePort([share], { "share-files/files-old/a.txt": "aGk=" });
	const postMessage = vi.fn();
	const onSharePlaced = vi.fn();
	alertRequests.length = 0;
	const tree = render(
		<HubWebView
			profile={profile}
			token=""
			initialPath={share.path}
			onPath={vi.fn()}
			onHubMenu={vi.fn()}
			share={share}
			onSharePlaced={onSharePlaced}
			sharePort={port}
		/>,
		{ createNodeMock: (node) => (node.type === "WebView" ? { postMessage } : null) },
	);
	const view = () => tree.root.findByType("WebView" as never);
	const message = (data: object, path = share.path) =>
		act(() => view().props.onMessage({ nativeEvent: { url: profile.origin + path, data: JSON.stringify(data) } }));
	const frames = () => postMessage.mock.calls.map(([raw]) => JSON.parse(raw));
	message({ type: "ready", capabilities: ["incomingShare", "needsYouNavigation"] });
	message({ type: "shareTarget", path: share.path });
	await settle();
	expect(frames().some((frame) => ["shareBegin", "shareFileChunk", "shareText"].includes(frame.type))).toBe(false);
	expect(alertRequests).toHaveLength(1);
	expect(onSharePlaced).not.toHaveBeenCalled();
	expect((await pendingShares(port)).map((pending) => pending.id)).toEqual([share.id]);
	act(() => tree.unmount());

	// The same hub still accepts an ordinary text share.
	alertRequests.length = 0;
	const textShare = { id: "text-old", hubId: profile.id, path: "/new", text: "text-sentinel", createdAt: "" };
	const textTree = render(
		<HubWebView
			profile={profile}
			token=""
			initialPath={textShare.path}
			onPath={vi.fn()}
			onHubMenu={vi.fn()}
			share={textShare}
		/>,
		{ createNodeMock: (node) => (node.type === "WebView" ? { postMessage } : null) },
	);
	const textView = () => textTree.root.findByType("WebView" as never);
	const textMessage = (data: object) =>
		act(() =>
			textView().props.onMessage({ nativeEvent: { url: profile.origin + textShare.path, data: JSON.stringify(data) } }),
		);
	textMessage({ type: "ready", capabilities: ["incomingShare"] });
	textMessage({ type: "shareTarget", path: textShare.path });
	await settle();
	expect(frames()).toContainEqual({
		type: "shareText",
		path: textShare.path,
		id: textShare.id,
		text: textShare.text,
	});
	expect(alertRequests).toHaveLength(0);
	act(() => textTree.unmount());
});

it("aborts an unreadable file share, alerts, and keeps it in the App Group", async () => {
	const profile = { id: "desk", name: "Desk", origin: "https://desk.example" };
	const share = {
		id: "unreadable-files",
		hubId: profile.id,
		path: "/new",
		text: "",
		createdAt: new Date(1).toISOString(),
		files: [{ relPath: "share-files/unreadable-files/a.txt", name: "a.txt", mediaType: "text/plain", size: 3 }],
	};
	const port = sharePort([share]);
	const onSharePlaced = vi.fn();
	const postMessage = vi.fn();
	alertRequests.length = 0;
	const tree = render(
		<HubWebView
			profile={profile}
			token=""
			initialPath={share.path}
			onPath={vi.fn()}
			onHubMenu={vi.fn()}
			share={share}
			onSharePlaced={onSharePlaced}
			sharePort={port}
		/>,
		{ createNodeMock: (node) => (node.type === "WebView" ? { postMessage } : null) },
	);
	const view = () => tree.root.findByType("WebView" as never);
	const message = (data: object) =>
		act(() =>
			view().props.onMessage({ nativeEvent: { url: profile.origin + share.path, data: JSON.stringify(data) } }),
		);
	const frames = () => postMessage.mock.calls.map(([raw]) => JSON.parse(raw));
	message({ type: "ready", capabilities: ["incomingShare", "incomingShareFiles"] });
	message({ type: "shareTarget", path: share.path });
	await settle();
	const begin = frames().findIndex((frame) => frame.type === "shareBegin");
	const abort = frames().findIndex((frame) => frame.type === "shareAbort");
	expect(begin).toBeGreaterThan(-1);
	expect(abort).toBeGreaterThan(begin);
	expect(frames().some((frame) => frame.type === "shareCommit")).toBe(false);
	expect(onSharePlaced).not.toHaveBeenCalled();
	expect(alertRequests).toHaveLength(1);
	expect(alertRequests[0]?.buttons).toBeUndefined();
	expect((await pendingShares(port)).map((pending) => pending.id)).toEqual([share.id]);
	act(() => tree.unmount());
});

it("abandons an in-flight file stream when the document reloads", async () => {
	const profile = { id: "desk", name: "Desk", origin: "https://desk.example" };
	const share = {
		id: "reload-files",
		hubId: profile.id,
		path: "/new",
		text: "shared-sentinel",
		createdAt: new Date(1).toISOString(),
		files: [
			{
				relPath: "share-files/reload-files/photo.heic",
				name: "photo.heic",
				mediaType: "image/heic",
				size: 4,
			},
		],
	};
	const port = sharePort([share], { "share-files/reload-files/photo.heic": "aGVpYw==" });
	let resolveEncode: ((value: { data: string; mediaType: "image/jpeg" | "image/png" }) => void) | undefined;
	const encodeSharedHeic = vi.fn(
		() =>
			new Promise<{ data: string; mediaType: "image/jpeg" | "image/png" }>((resolve) => {
				resolveEncode = resolve;
			}),
	);
	const onSharePlaced = vi.fn();
	const postMessage = vi.fn();
	const tree = render(
		<HubWebView
			profile={profile}
			token=""
			initialPath={share.path}
			onPath={vi.fn()}
			onHubMenu={vi.fn()}
			share={share}
			onSharePlaced={onSharePlaced}
			sharePort={port}
			encodeSharedHeic={encodeSharedHeic}
		/>,
		{ createNodeMock: (node) => (node.type === "WebView" ? { postMessage } : null) },
	);
	const view = () => tree.root.findByType("WebView" as never);
	const message = (data: object) =>
		act(() =>
			view().props.onMessage({ nativeEvent: { url: profile.origin + share.path, data: JSON.stringify(data) } }),
		);
	const frames = () => postMessage.mock.calls.map(([raw]) => JSON.parse(raw));
	message({ type: "ready", capabilities: ["incomingShare", "incomingShareFiles"] });
	message({ type: "shareTarget", path: share.path });
	await settle();
	expect(frames()).toContainEqual({
		type: "shareBegin",
		path: share.path,
		id: share.id,
		text: share.text,
		fileCount: 1,
	});
	act(() => view().props.onLoadStart());
	resolveEncode?.({ data: "anBlZw==", mediaType: "image/jpeg" });
	await settle();
	expect(frames().some((frame) => frame.type === "shareCommit")).toBe(false);
	message({ type: "sharePlaced", path: share.path, id: share.id });
	await settle();
	expect(onSharePlaced).not.toHaveBeenCalled();
	expect((await pendingShares(port)).map((pending) => pending.id)).toEqual([share.id]);
	act(() => tree.unmount());
});

it("releases an interrupted file share and streams it again when the workspace returns", async () => {
	const profile = { id: "desk", name: "Desk", origin: "https://desk.example" };
	const share = {
		id: "covered-files",
		hubId: profile.id,
		path: "/new",
		text: "shared-sentinel",
		createdAt: new Date(1).toISOString(),
		files: [{ relPath: "share-files/covered-files/photo.heic", name: "photo.heic", mediaType: "image/heic", size: 4 }],
	};
	const port = sharePort([share], { "share-files/covered-files/photo.heic": "aGVpYw==" });
	const resolved: ((value: { data: string; mediaType: "image/jpeg" | "image/png" }) => void)[] = [];
	const encodeSharedHeic = vi.fn(
		() =>
			new Promise<{ data: string; mediaType: "image/jpeg" | "image/png" }>((resolve) => {
				resolved.push(resolve);
			}),
	);
	const onSharePlaced = vi.fn();
	const postMessage = vi.fn();
	const tree = render(
		<HubWebView
			profile={profile}
			token=""
			initialPath={share.path}
			onPath={vi.fn()}
			onHubMenu={vi.fn()}
			share={share}
			onSharePlaced={onSharePlaced}
			sharePort={port}
			encodeSharedHeic={encodeSharedHeic}
		/>,
		{ createNodeMock: (node) => (node.type === "WebView" ? { postMessage } : null) },
	);
	const view = () => tree.root.findByType("WebView" as never);
	const message = (data: object) =>
		act(() =>
			view().props.onMessage({ nativeEvent: { url: profile.origin + share.path, data: JSON.stringify(data) } }),
		);
	const frames = () => postMessage.mock.calls.map(([raw]) => JSON.parse(raw));
	const begins = () => frames().filter((frame) => frame.type === "shareBegin");
	const commits = () => frames().filter((frame) => frame.type === "shareCommit");

	message({ type: "ready", capabilities: ["incomingShare", "incomingShareFiles"] });
	message({ type: "shareTarget", path: share.path });
	await settle();
	expect(begins()).toHaveLength(1);
	expect(resolved).toHaveLength(1);

	// A picker covers the workspace while the first photo is still encoding.
	message({ type: "covered", active: true });
	expect(frames()).toContainEqual({ type: "shareAbort", path: share.path, id: share.id });
	message({ type: "covered", active: false });
	await settle();
	// The receipt is released, so a fresh stream starts even though the first
	// encode has not answered.
	expect(begins()).toHaveLength(2);
	expect(resolved).toHaveLength(2);
	resolved[1]?.({ data: "anBlZw==", mediaType: "image/jpeg" });
	await settle();
	expect(frames()).toContainEqual({
		type: "shareFileChunk",
		path: share.path,
		id: share.id,
		index: 0,
		chunkIndex: 0,
		chunkCount: 1,
		name: "photo.jpg",
		mediaType: "image/jpeg",
		data: "anBlZw==",
	});
	expect(commits()).toHaveLength(1);
	// The abandoned first encode landing later neither commits nor aborts.
	const settled = frames().length;
	resolved[0]?.({ data: "b2xk", mediaType: "image/jpeg" });
	await settle();
	expect(frames().slice(settled)).toEqual([]);
	message({ type: "sharePlaced", path: share.path, id: share.id });
	await settle();
	expect(onSharePlaced).toHaveBeenCalledExactlyOnceWith(share.id, share.path);
	act(() => tree.unmount());
});

it("aborts a file share when the web withdraws its target and streams again when it returns", async () => {
	const profile = { id: "desk", name: "Desk", origin: "https://desk.example" };
	const share = {
		id: "withdrawn-files",
		hubId: profile.id,
		path: "/new",
		text: "shared-sentinel",
		createdAt: new Date(1).toISOString(),
		files: [
			{ relPath: "share-files/withdrawn-files/photo.heic", name: "photo.heic", mediaType: "image/heic", size: 4 },
		],
	};
	const port = sharePort([share], { "share-files/withdrawn-files/photo.heic": "aGVpYw==" });
	const resolved: ((value: { data: string; mediaType: "image/jpeg" | "image/png" }) => void)[] = [];
	const encodeSharedHeic = vi.fn(
		() =>
			new Promise<{ data: string; mediaType: "image/jpeg" | "image/png" }>((resolve) => {
				resolved.push(resolve);
			}),
	);
	const onSharePlaced = vi.fn();
	const postMessage = vi.fn();
	const tree = render(
		<HubWebView
			profile={profile}
			token=""
			initialPath={share.path}
			onPath={vi.fn()}
			onHubMenu={vi.fn()}
			share={share}
			onSharePlaced={onSharePlaced}
			sharePort={port}
			encodeSharedHeic={encodeSharedHeic}
		/>,
		{ createNodeMock: (node) => (node.type === "WebView" ? { postMessage } : null) },
	);
	const view = () => tree.root.findByType("WebView" as never);
	const message = (data: object) =>
		act(() =>
			view().props.onMessage({ nativeEvent: { url: profile.origin + share.path, data: JSON.stringify(data) } }),
		);
	const frames = () => postMessage.mock.calls.map(([raw]) => JSON.parse(raw));
	const begins = () => frames().filter((frame) => frame.type === "shareBegin");
	const commits = () => frames().filter((frame) => frame.type === "shareCommit");

	message({ type: "ready", capabilities: ["incomingShare", "incomingShareFiles"] });
	message({ type: "shareTarget", path: share.path });
	await settle();
	expect(begins()).toHaveLength(1);

	// A withdrawal naming another path leaves this target alone.
	message({ type: "shareTarget", path: null, from: "/s/elsewhere" });
	expect(frames().some((frame) => frame.type === "shareAbort")).toBe(false);
	// The composer withdraws this target mid-stream.
	message({ type: "shareTarget", path: null, from: share.path });
	expect(frames()).toContainEqual({ type: "shareAbort", path: share.path, id: share.id });
	// The abandoned encode landing later cannot commit into the withdrawn target.
	resolved[0]?.({ data: "anBlZw==", mediaType: "image/jpeg" });
	await settle();
	expect(commits()).toHaveLength(0);

	message({ type: "shareTarget", path: share.path });
	await settle();
	expect(begins()).toHaveLength(2);
	resolved[1]?.({ data: "anBlZw==", mediaType: "image/jpeg" });
	await settle();
	expect(commits()).toHaveLength(1);
	message({ type: "sharePlaced", path: share.path, id: share.id });
	await settle();
	expect(onSharePlaced).toHaveBeenCalledExactlyOnceWith(share.id, share.path);
	act(() => tree.unmount());
});


it("blocks entity link schemes from reaching Linking.openURL or triggering redirect errors", async () => {
	const { Linking } = await import("react-native");
	const mutableLinking = Linking as unknown as { openURL?: ReturnType<typeof vi.fn> };
	const prevOpenURL = mutableLinking.openURL;
	const openURL = vi.fn();
	mutableLinking.openURL = openURL;
	const profile = { id: "desk", name: "Desk", origin: "https://desk.example" };
	const tree = render(
		<HubWebView profile={profile} token="saved" initialPath="/" onPath={vi.fn()} onHubMenu={vi.fn()} />,
	);
	onTestFinished(() => {
		if (prevOpenURL === undefined) delete mutableLinking.openURL;
		else mutableLinking.openURL = prevOpenURL;
		act(() => tree.unmount());
	});
	const view = () => tree.root.findByType("WebView" as never);

	for (const url of [
		"job:job_02wMz5TxvEMoJEDTDGOTil_000000000123",
		"task:7",
		"agent:dlg_02wMz5TxvEMoJEDTDGOTil",
		"session:local:sess_1",
	]) {
		let allowed = true;
		act(() => {
			allowed = view().props.onShouldStartLoadWithRequest({
				url,
				isTopFrame: true,
				navigationType: "click",
			});
			view().props.onOpenWindow({ nativeEvent: { targetUrl: url } });
		});
		expect(allowed).toBe(false);
		expect(tree.root.findAllByType("WebView" as never)).toHaveLength(1);
	}
	await settle();
	expect(openURL).not.toHaveBeenCalled();
	expect(tree.root.findAllByType("WebView" as never)).toHaveLength(1);
});
