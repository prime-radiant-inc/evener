import { useIsFocused } from "@react-navigation/native";
import { StatusBar } from "expo-status-bar";
import { useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState } from "react";
import { ActivityIndicator, Alert, AppState, Linking, View } from "react-native";
import { SafeAreaView, useSafeAreaInsets } from "react-native-safe-area-context";
import { WebView, type WebViewMessageEvent } from "react-native-webview";
import { useHoldAlerts, useWorkspaceDocument } from "../alerts/alertsContext";
import { type AlertPreferences, DEFAULT_ALERT_PREFERENCES } from "../alerts/alertCenter";
import { alertPreferences } from "../alerts/nativeAlertPreferences";
import type { HubProfile } from "../connection";
import { useSystemGlass } from "../design/systemGlass";
import { paletteFor } from "../design/tokens";
import { haptic } from "../haptics";
import { workspaceSessionRef } from "../location";
import { externalMarkdownLink } from "../markdownLinks";
import type { SharePort, WorkspaceShare } from "../share/sharePayload";
import { Button } from "../sheet/Grouped";
import { ErrorMessage, useColors } from "../ui";
import { type ButtonFrame, CreateSessionButton, isButtonFrame } from "./CreateSessionButton";
import { sharedHubTranscriptCache } from "./hubTranscriptCache";
import { hubPagePath, hubPageSource } from "./hubWebPolicy";
import { chunkBase64, type HeicEncoder, prepareSharedFile } from "./shareFilePrep";
import { type HubTranscriptCacheBackend, createTranscriptCacheBridge } from "./transcriptCacheBridge";
import {
	type EdgeAction,
	EdgeSessionToolbar,
	type HeaderAction,
	isNeedsYouCount,
	isSessionHeader,
	SessionHeader,
	type SessionHeaderState,
	type SessionsToolbar,
} from "./SessionHeader";

interface HubWebViewProps {
	profile: HubProfile;
	token: string;
	initialPath: string;
	onPath(path: string): void;
	onHubMenu(): void;
	share?: WorkspaceShare;
	/** The share was placed in the destination `path`. The app's intake decides
	 * whether that acknowledgement owns the share, so a superseded destination's
	 * receipt cannot finish one a newer destination is still streaming. */
	onSharePlaced?(id: string, path: string): void;
	/** The App Group directory shares read from. Production uses the app group;
	 * tests and the app hand in one port so intake and delivery read the same
	 * files. */
	sharePort?: SharePort;
	/** A HEIC encoder seam for unit tests; production loads the native picker
	 * lazily when a photo converts. */
	encodeSharedHeic?: HeicEncoder;
	/** Test seam: the native SQLite cache backend. Production loads it lazily. */
	transcriptCacheBackend?: HubTranscriptCacheBackend;
}

interface HubCapabilities {
	incomingShare: boolean;
	incomingShareFiles: boolean;
	needsYouNavigation: boolean;
}

/** The action each update alert names, and whether its share is already saved on this iPhone. */
const HUB_UPDATE_FEATURE_COPY: Record<keyof HubCapabilities, { action: string; shareSaved?: boolean }> = {
	incomingShare: { action: "receive this share", shareSaved: true },
	incomingShareFiles: { action: "receive shared files", shareSaved: true },
	needsYouNavigation: { action: "open grouped Needs You alerts" },
};

function capabilitiesFrom(value: unknown): HubCapabilities {
	const capabilities = Array.isArray(value) ? (value as unknown[]) : [];
	return {
		incomingShare: capabilities.includes("incomingShare"),
		incomingShareFiles: capabilities.includes("incomingShareFiles"),
		needsYouNavigation: capabilities.includes("needsYouNavigation"),
	};
}

function isNeedsYouPath(path: string, origin: string): boolean {
	try {
		const url = new URL(path, origin);
		return url.pathname === "/" && url.searchParams.get("attention") === "needs-you";
	} catch {
		return false;
	}
}

function initialEntryPath(path: string, origin: string, share?: WorkspaceShare): string {
	return isNeedsYouPath(path, origin) || share?.path === path ? "/" : path;
}

/** One share's delivery to one destination. Picking another conversation for
 * the same pending share is a separate delivery, so it gets its own stream. */
function shareDeliveryKey(id: string, path: string): string {
	return `${id}\u0000${path}`;
}

export function HubWebView({
	profile,
	token,
	initialPath,
	onPath,
	onHubMenu,
	share,
	onSharePlaced,
	sharePort,
	encodeSharedHeic,
	transcriptCacheBackend,
}: HubWebViewProps) {
	const { origin } = profile;
	const { palette } = useColors();
	const web = useRef<WebView<unknown>>(null);
	const reportRoute = useRef(onPath);
	reportRoute.current = onPath;
	const transcriptCacheBridge = useMemo(
		() =>
			createTranscriptCacheBridge({
				hubId: profile.id,
				backend: transcriptCacheBackend ?? sharedHubTranscriptCache(),
				postMessage: (message) => web.current?.postMessage(JSON.stringify(message)),
			}),
		[profile.id, transcriptCacheBackend],
	);
	useEffect(() => () => transcriptCacheBridge.dispose(), [transcriptCacheBridge]);
	const [entryPath, setEntryPath] = useState(() => initialEntryPath(initialPath, origin, share));
	const currentPath = useRef(initialEntryPath(initialPath, origin, share));
	const pendingNeedsYou = useRef(isNeedsYouPath(initialPath, origin));
	const [bridgeReady, setBridgeReady] = useState(false);
	const [hubCapabilities, setHubCapabilities] = useState<HubCapabilities | null>(null);
	const [loaded, setLoaded] = useState(false);
	const [error, setError] = useState<string | null>(null);
	const [editing, setEditing] = useState(false);
	const [readingDocument, setReadingDocument] = useState(false);
	const [covered, setCovered] = useState(false);
	const [shareTarget, setShareTarget] = useState<{ path: string } | null>(null);
	const deliveredShares = useRef(new Map<string, { hubId: string; path: string; hasFiles: boolean }>());
	// The one file delivery in flight, by its destination-scoped key; a retarget
	// cancels it before the next destination's run starts.
	const activeFileDeliveryRef = useRef<{ key: string } | null>(null);
	const documentGenerationRef = useRef(0);
	const navigatedShareId = useRef<string | null>(null);
	const [header, setHeader] = useState<SessionHeaderState | null>(null);
	const [sessionsToolbar, setSessionsToolbar] = useState<SessionsToolbar | null>(null);
	const [restoringSession, setRestoringSession] = useState(() =>
		initialPath.startsWith("/s/") ? workspaceSessionRef(initialPath) : null,
	);
	const pendingHeaderAction = useRef<HeaderAction | null>(null);
	const endRestore = useCallback(() => {
		pendingHeaderAction.current = null;
		setRestoringSession(null);
	}, []);
	const [createButton, setCreateButton] = useState<{ id: string; frame: ButtonFrame } | null>(null);
	const [hubDark, setHubDark] = useState<boolean | null>(null);
	const focused = useIsFocused();
	const activeCreate = focused && !error ? createButton : null;
	useLayoutEffect(() => {
		if (activeCreate) web.current?.postMessage(JSON.stringify({ type: "createButtonShown", id: activeCreate.id }));
	}, [activeCreate]);
	const glass = useSystemGlass();
	const { top, left, right, bottom } = useSafeAreaInsets();
	// A vertical system bar reserves one window edge; landscape cutouts reserve both.
	// The rail the native app owns spans that reserved edge's width, on its side.
	const edge = useMemo(
		() =>
			top === 0 && Math.min(left, right) === 0 && Math.max(left, right) >= 44
				? { side: left >= 44 ? ("left" as const) : ("right" as const), width: Math.max(left, right) }
				: null,
		[top, left, right],
	);
	const edgeToolbar = edge !== null;
	const material = JSON.stringify({ type: "material", glass, edgeToolbar });
	const headerAction = useCallback(
		(id: string | null, action: EdgeAction) => {
			if (id !== null) {
				const type = sessionsToolbar?.id === id ? "sessionsAction" : "headerAction";
				web.current?.postMessage(JSON.stringify({ type, id, action }));
			} else if (restoringSession && (action === "find" || action === "overview")) {
				pendingHeaderAction.current = action;
			}
		},
		[restoringSession, sessionsToolbar?.id],
	);
	useLayoutEffect(() => {
		if (!focused || error || readingDocument || covered) endRestore();
	}, [focused, error, readingDocument, covered, endRestore]);
	useLayoutEffect(() => {
		if (bridgeReady) web.current?.postMessage(material);
	}, [bridgeReady, material]);
	const inFront = bridgeReady && focused && !error;
	const shareHasFiles = Boolean(share?.files && share.files.length > 0);
	const requiredShareFeature: keyof HubCapabilities = shareHasFiles ? "incomingShareFiles" : "incomingShare";
	const requiredShareCapability = hubCapabilities?.[requiredShareFeature];
	const needsYouNavigationAvailable = hubCapabilities?.needsYouNavigation;
	const post = (message: object) => web.current?.postMessage(JSON.stringify(message));
	useEffect(() => {
		if (
			!inFront ||
			covered ||
			requiredShareCapability !== true ||
			!share ||
			share.hubId !== profile.id ||
			share.path !== shareTarget?.path ||
			initialPath !== share.path
		) {
			return;
		}
		if (!shareHasFiles) {
			deliveredShares.current.set(shareDeliveryKey(share.id, share.path), {
				hubId: share.hubId,
				path: share.path,
				hasFiles: false,
			});
			post({ type: "shareText", path: share.path, id: share.id, text: share.text });
			return;
		}
		const files = share.files;
		if (!files) return;
		const key = shareDeliveryKey(share.id, share.path);
		// A file share streams once per destination. The receipt is cleared by a
		// reload, which is what lets a retry after a hub update run again.
		if (deliveredShares.current.has(key) || activeFileDeliveryRef.current?.key === key) return;
		const run = { key };
		activeFileDeliveryRef.current = run;
		const id = share.id;
		const path = share.path;
		const text = share.text;
		const generation = documentGenerationRef.current;
		let cancelled = false;
		let settled = false;
		void (async () => {
			try {
				deliveredShares.current.set(key, { hubId: share.hubId, path, hasFiles: true });
				post({ type: "shareBegin", path, id, text, fileCount: files.length });
				const port = sharePort ?? (await import("../share/appGroupSharePort")).appGroupSharePort();
				if (cancelled || documentGenerationRef.current !== generation) return;
				for (let index = 0; index < files.length; index += 1) {
					const file = files[index];
					if (!file) continue;
					const prepared = await prepareSharedFile(file, port, encodeSharedHeic);
					// Cleanup cancelled this run and released its receipt already; a
					// superseded prepare must post nothing into the live document.
					if (cancelled || documentGenerationRef.current !== generation) return;
					const chunks = chunkBase64(prepared.data);
					for (let chunkIndex = 0; chunkIndex < chunks.length; chunkIndex += 1) {
						post({
							type: "shareFileChunk",
							path,
							id,
							index,
							chunkIndex,
							chunkCount: chunks.length,
							name: prepared.name,
							mediaType: prepared.mediaType,
							data: chunks[chunkIndex] ?? "",
						});
					}
				}
				if (!cancelled && documentGenerationRef.current === generation) {
					settled = true;
					post({ type: "shareCommit", path, id });
				}
			} catch {
				// A superseded run's rejection must not clobber a newer retry.
				if (!cancelled && documentGenerationRef.current === generation) {
					settled = true;
					deliveredShares.current.delete(key);
					post({ type: "shareAbort", path, id });
					Alert.alert(
						"Could not open shared files",
						"The files could not be read from this iPhone. Try sharing them again.",
					);
				}
			} finally {
				if (activeFileDeliveryRef.current === run) activeFileDeliveryRef.current = null;
			}
		})();
		return () => {
			cancelled = true;
			if (!settled && documentGenerationRef.current === generation) {
				deliveredShares.current.delete(key);
				if (activeFileDeliveryRef.current === run) activeFileDeliveryRef.current = null;
				post({ type: "shareAbort", path, id });
			}
		};
	}, [
		inFront,
		covered,
		requiredShareCapability,
		share,
		shareHasFiles,
		shareTarget?.path,
		initialPath,
		profile.id,
		sharePort,
		encodeSharedHeic,
	]);
	useWorkspaceDocument(profile.id, readingDocument && bridgeReady && !error);
	useHoldAlerts(inFront && (editing || readingDocument), "quiet");
	useHoldAlerts(inFront && covered, "covered");
	const source = useMemo(() => {
		const page = hubPageSource(origin, entryPath, token);
		return page && { ...page, websiteDataStoreIdentifier: profile.id };
	}, [origin, entryPath, token, profile.id]);
	const shareFile = async (
		ref: string,
		path: string,
		explicitDownload = false,
		namePath = path.startsWith("/") ? path.slice(path.lastIndexOf("/") + 1) : path,
	) => {
		try {
			const { shareSessionDocument } = await import("../reader/shareDocumentNative");
			await shareSessionDocument({
				origin,
				token,
				sessionRef: ref,
				path,
				namePath,
				...(explicitDownload ? { explicitDownload: true } : {}),
			});
		} catch {
			Alert.alert("Could not share this document", "It could not be saved from this hub. Try again.");
		}
	};
	const reportPath = (path: string) => {
		if (pendingNeedsYou.current) {
			if (path === "/") return;
			if (!isNeedsYouPath(path, origin)) pendingNeedsYou.current = false;
		}
		if (share?.hubId === profile.id && share.path === initialPath && path === "/" && requiredShareCapability !== true)
			return;
		if (path === currentPath.current) return;
		endRestore();
		currentPath.current = path;
		setEditing(false);
		onPath(path);
	};
	const resetDocument = useCallback(() => {
		documentGenerationRef.current += 1;
		activeFileDeliveryRef.current = null;
		deliveredShares.current.clear();
		navigatedShareId.current = null;
		setShareTarget(null);
		setBridgeReady(false);
		setHubCapabilities(null);
		setLoaded(false);
		setEditing(false);
		setReadingDocument(false);
		setCovered(false);
		setHeader(null);
		setSessionsToolbar(null);
		setCreateButton(null);
		setHubDark(null);
	}, []);
	const retry = useCallback(() => {
		resetDocument();
		setEntryPath(currentPath.current);
		setLoaded(false);
		setError(null);
	}, [resetDocument]);
	useEffect(() => {
		if (!error) return;
		const subscription = AppState.addEventListener("change", (next) => {
			if (next === "active") retry();
		});
		const timer = setTimeout(() => {
			if (AppState.currentState === "active") retry();
		}, 8000);
		return () => {
			subscription.remove();
			clearTimeout(timer);
		};
	}, [error, retry]);
	// An alert can open a different session in the already-mounted workspace.
	// A location reported back by that same workspace needs no navigation.
	useEffect(() => {
		if (initialPath === currentPath.current) return;
		const path = hubPagePath(origin, origin + initialPath);
		if (!path) return;
		if (share?.hubId === profile.id && share.path === path && requiredShareCapability !== true) return;
		if (isNeedsYouPath(path, origin) && needsYouNavigationAvailable !== true) {
			pendingNeedsYou.current = true;
			return;
		}
		endRestore();
		currentPath.current = path;
		if (pendingNeedsYou.current && !isNeedsYouPath(path, origin)) pendingNeedsYou.current = false;
		if (share?.hubId === profile.id && share.path === path) navigatedShareId.current = share.id;
		if (bridgeReady && web.current) web.current.postMessage(JSON.stringify({ type: "navigate", path }));
		else setEntryPath(path);
	}, [
		initialPath,
		bridgeReady,
		requiredShareCapability,
		needsYouNavigationAvailable,
		share,
		profile.id,
		origin,
		endRestore,
	]);
	useEffect(() => {
		if (share?.hubId !== profile.id || share.path !== initialPath) navigatedShareId.current = null;
	}, [share?.id, share?.hubId, share?.path, profile.id, initialPath]);
	useEffect(() => {
		if (
			!bridgeReady ||
			requiredShareCapability !== true ||
			share?.hubId !== profile.id ||
			share.path !== initialPath ||
			share.path !== currentPath.current ||
			navigatedShareId.current === share.id
		)
			return;
		navigatedShareId.current = share.id;
		web.current?.postMessage(JSON.stringify({ type: "navigate", path: share.path }));
	}, [bridgeReady, requiredShareCapability, share, profile.id, initialPath]);
	const requestHubUpdate = useCallback(
		(feature: keyof HubCapabilities) => {
			const { action, shareSaved } = HUB_UPDATE_FEATURE_COPY[feature];
			const message = `Update ${profile.name} in Settings → Hub → Updates to ${action}.${
				shareSaved ? " The share is saved on this iPhone." : ""
			}`;
			Alert.alert("Hub update needed", message, [
				{
					text: "Not now",
					style: "cancel",
					onPress: () => {
						if (feature === "needsYouNavigation") pendingNeedsYou.current = false;
						reportRoute.current(currentPath.current);
					},
				},
				{ text: "Try again", onPress: () => web.current?.reload() },
			]);
		},
		[profile.name],
	);
	useEffect(() => {
		if (share?.hubId === profile.id && share.path === initialPath && requiredShareCapability === false)
			requestHubUpdate(requiredShareFeature);
		if (isNeedsYouPath(initialPath, origin) && needsYouNavigationAvailable === false)
			requestHubUpdate("needsYouNavigation");
	}, [
		requiredShareCapability,
		requiredShareFeature,
		needsYouNavigationAvailable,
		share?.id,
		share?.hubId,
		share?.path,
		profile.id,
		initialPath,
		origin,
		requestHubUpdate,
	]);

	function message({ nativeEvent }: WebViewMessageEvent) {
		const documentPath = hubPagePath(origin, nativeEvent.url);
		if (!documentPath) return;
		let data;
		try {
			data = JSON.parse(nativeEvent.data);
		} catch {
			return;
		}
		if (!data || typeof data !== "object") return;
		if (transcriptCacheBridge.handleMessage(data)) return;
		const onRestoredSession =
			restoringSession !== null &&
			workspaceSessionRef(documentPath) === restoringSession &&
			workspaceSessionRef(currentPath.current) === restoringSession &&
			workspaceSessionRef(initialPath) === restoringSession;
		switch (data.type) {
			case "getAlertPreferences":
				web.current?.postMessage(
					JSON.stringify({ type: "alertPreferences", preferences: alertPreferences().getSnapshot() }),
				);
				break;
			case "setAlertPreference": {
				const preferences = alertPreferences();
				if (
					typeof data.key !== "string" ||
					!Object.hasOwn(DEFAULT_ALERT_PREFERENCES, data.key) ||
					typeof data.value !== "boolean"
				)
					break;
				const key = data.key as keyof AlertPreferences;
				preferences.set({ [key]: data.value });
				web.current?.postMessage(JSON.stringify({ type: "alertPreferences", preferences: preferences.getSnapshot() }));
				break;
			}
			case "legacyHub":
				setHubCapabilities(
					(current) => current ?? { incomingShare: false, incomingShareFiles: false, needsYouNavigation: false },
				);
				break;
			case "shareTarget":
				if (data.path === null) {
					setShareTarget((current) => (typeof data.from === "string" && current?.path !== data.from ? current : null));
				} else if (typeof data.path === "string" && data.path === new URL(nativeEvent.url).pathname) {
					setShareTarget({ path: data.path });
				}
				break;
			case "sharePlaced": {
				const key = shareDeliveryKey(data.id, data.path);
				const delivery = deliveredShares.current.get(key);
				if (!delivery || delivery.hubId !== profile.id) break;
				// A retained launch draft can finish after navigation or while a picker
				// covers the workspace. Its receipt belongs to this WebKit document.
				const accepted =
					documentPath === currentPath.current ||
					(delivery.path === "/new" && documentPath === delivery.path) ||
					delivery.hasFiles;
				if (accepted) {
					deliveredShares.current.delete(key);
					onSharePlaced?.(data.id, delivery.path);
				}
				break;
			}
			case "appearance":
				if (typeof data.dark === "boolean") setHubDark(data.dark);
				break;
			case "sessionHeader": {
				const next = isSessionHeader(data.header) ? data.header : null;
				const pending = pendingHeaderAction.current;
				if (
					next &&
					onRestoredSession &&
					(next.sessionRef === undefined || next.sessionRef === restoringSession) &&
					pending &&
					focused &&
					!error
				) {
					headerAction(next.id, pending);
				}
				endRestore();
				setHeader(next);
				break;
			}
			case "createButton":
				if (typeof data.id !== "string" || !data.id) break;
				if (isButtonFrame(data.frame)) setCreateButton({ id: data.id, frame: data.frame });
				else if (data.frame === null) setCreateButton((current) => (current?.id === data.id ? null : current));
				break;
			case "sessionsToolbar":
				if (typeof data.id !== "string" || !data.id) break;
				if (data.mode === "list" || data.mode === "launcher") {
					endRestore();
					setSessionsToolbar(
						data.mode === "list"
							? { id: data.id, mode: "list" }
							: { id: data.id, mode: "launcher", search: data.search === true },
					);
				} else if (data.mode === "overview" && isNeedsYouCount(data.needsYou)) {
					endRestore();
					setSessionsToolbar({ id: data.id, mode: data.mode, needsYou: data.needsYou });
				} else if (
					data.mode === "navigation" &&
					typeof data.back === "boolean" &&
					isNeedsYouCount(data.needsYou) &&
					(data.destination === null || data.destination === "open" || data.destination === "board")
				) {
					endRestore();
					setSessionsToolbar({
						id: data.id,
						mode: data.mode,
						back: data.back,
						destination: data.destination,
						needsYou: data.needsYou,
						search: data.search === true,
					});
				} else if (data.mode === null) {
					setSessionsToolbar((current) => (current?.id === data.id ? null : current));
				}
				break;
			case "ready":
				setHubCapabilities(capabilitiesFrom(data.capabilities));
				if (!onRestoredSession) endRestore();
				if (bridgeReady) web.current?.postMessage(material);
				else setBridgeReady(true);
				break;
			case "route": {
				const path = typeof data.path === "string" && hubPagePath(origin, origin + data.path);
				if (path) reportPath(path);
				break;
			}
			case "hubMenu":
				setEditing(false);
				onHubMenu();
				break;
			case "editing":
				if (typeof data.active === "boolean") setEditing(data.active);
				break;
			case "readingDocument":
				if (typeof data.active === "boolean") setReadingDocument(data.active);
				break;
			case "covered":
				if (typeof data.active === "boolean") setCovered(data.active);
				break;
			case "shareDocument":
				if (typeof data.ref === "string" && data.ref && typeof data.path === "string" && data.path)
					void shareFile(data.ref, data.path, false, typeof data.namePath === "string" ? data.namePath : undefined);
				break;
			case "haptic":
				if (data.kind === "light") haptic(data.kind);
				break;
		}
	}
	function openLink(address: string) {
		const href = externalMarkdownLink(address);
		if (!href) return;
		const url = new URL(href);
		if (url.origin === origin) {
			const ref = url.searchParams.get("session");
			const path = url.searchParams.get("path");
			if (url.pathname === "/doc/file" && url.searchParams.get("format") === "download" && ref && path) {
				void shareFile(ref, path, true, url.searchParams.get("name") || undefined);
			} else {
				const page = hubPagePath(origin, href);
				if (page && page !== currentPath.current)
					web.current?.injectJavaScript(`location.assign(${JSON.stringify(page)}); true;`);
			}
		} else {
			void Linking.openURL(href).catch(() => Alert.alert("Could not open this link"));
		}
	}
	if (error || !source)
		return (
			<SafeAreaView
				style={{
					flex: 1,
					justifyContent: "center",
					alignItems: "center",
					gap: 12,
					paddingHorizontal: 16,
					backgroundColor: palette.canvas,
				}}
			>
				<ErrorMessage message={error ?? "Edit the saved token to open this hub on iPhone."} />
				{source && <Button label="Try again" primary compact onPress={retry} />}
				<Button label="Hubs on this iPhone" onPress={onHubMenu} />
			</SafeAreaView>
		);
	const activeHeader = focused && (edgeToolbar || !header?.split) ? header : null;
	const hubPalette = focused && hubDark !== null ? paletteFor(hubDark ? "dark" : "light") : null;
	return (
		<SafeAreaView
			edges={["top", "left", "right"]}
			style={{ flex: 1, backgroundColor: hubPalette?.surface ?? palette.canvas }}
		>
			{hubPalette && <StatusBar style={hubPalette.scheme === "dark" ? "light" : "dark"} />}
			{loaded && !activeHeader && (!bridgeReady || currentPath.current.startsWith("/thread/")) && (
				<View style={{ alignItems: "flex-end" }}>
					<Button label="Hubs on this iPhone" onPress={onHubMenu} />
				</View>
			)}
			<View style={{ flex: 1 }}>
				<WebView<unknown>
					ref={web}
					source={source}
					applicationNameForUserAgent="EvenerNative/1 EvenerSessionHeader/1 EvenerWorkspaceControls/1 EvenerSessionsToolbar/1 EvenerPaneNavigation/1 EvenerSQLiteCache/1"
					injectedJavaScriptBeforeContentLoaded={`window.evenerEdgeToolbar = ${edgeToolbar}; true;`}
					// A whitelist miss makes RNCWebView open the URL in the OS itself.
					// Route every scheme through our user-navigation check instead.
					originWhitelist={["*"]}
					onShouldStartLoadWithRequest={(request) => {
						if (hubPagePath(origin, request.url)) return true;
						if (request.isTopFrame) {
							if (request.navigationType === "click") openLink(request.url);
							else setError("The hub redirected outside its workspace.");
						}
						return false;
					}}
					onOpenWindow={({ nativeEvent }) => openLink(nativeEvent.targetUrl)}
					onMessage={message}
					onLoadStart={resetDocument}
					onLoad={({ nativeEvent }) => {
						setLoaded(true);
						const path = hubPagePath(origin, nativeEvent.url);
						if (path) {
							reportPath(path);
							web.current?.injectJavaScript(
								'(() => { const root = document.getElementById("root"); if (root && !root.hasAttribute("data-iphone-host-capabilities")) window.ReactNativeWebView?.postMessage(JSON.stringify({ type: "legacyHub" })); })(); true;',
							);
						}
					}}
					onError={() => setError(`Could not reach ${profile.name}.`)}
					onHttpError={({ nativeEvent }) => {
						if (hubPagePath(origin, nativeEvent.url)) {
							setError(
								nativeEvent.statusCode === 401
									? "Check the token in this hub’s saved connection."
									: `The hub returned HTTP ${nativeEvent.statusCode}.`,
							);
						}
					}}
					onContentProcessDidTerminate={() => {
						transcriptCacheBridge.reset();
						setError("Reopening the hub workspace…");
					}}
					startInLoadingState
					renderLoading={() => (
						<View
							style={{
								position: "absolute",
								inset: 0,
								justifyContent: "center",
								alignItems: "center",
								gap: 12,
								backgroundColor: palette.canvas,
							}}
						>
							<ActivityIndicator accessibilityLabel={`Opening ${profile.name}`} />
							<Button label="Hubs on this iPhone" onPress={onHubMenu} />
						</View>
					)}
					automaticallyAdjustContentInsets={false}
					contentInsetAdjustmentBehavior="never"
					contentMode="mobile"
					allowsBackForwardNavigationGestures
					hideKeyboardAccessoryView
					style={{ backgroundColor: (hubPalette ?? palette).canvas }}
				/>
				{!edge && activeHeader ? (
					<SessionHeader header={activeHeader} glass={glass} palette={hubPalette ?? palette} onAction={headerAction} />
				) : null}
				{activeCreate && (
					<CreateSessionButton
						frame={activeCreate.frame}
						palette={hubPalette ?? palette}
						glass={glass}
						onPress={() => web.current?.postMessage(JSON.stringify({ type: "createSession", id: activeCreate.id }))}
					/>
				)}
			</View>
			{edge && focused && (sessionsToolbar || activeHeader || restoringSession) ? (
				<EdgeSessionToolbar
					header={activeHeader}
					sessionsToolbar={sessionsToolbar}
					palette={hubPalette ?? palette}
					edge={edge}
					glass={glass}
					bottomInset={bottom}
					onAction={headerAction}
				/>
			) : null}
		</SafeAreaView>
	);
}
