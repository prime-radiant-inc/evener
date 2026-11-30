// Where a share goes (spec: share intent). One sheet, opened over whatever was
// in front: New session, the active hub's live sessions, or an older session
// found with the Board's own search. Choosing a session writes the shared text
// into its saved draft, so the composer holds it when the session opens; only
// after that write lands is the share dropped from the app group.
import { useEffect, useLayoutEffect, useRef, useState, useSyncExternalStore } from "react";
import { Alert, Pressable, ScrollView, Text, View } from "react-native";
import type { SearchResult } from "@evener/appwire-client";
import { countSearchMatches, formatBytes } from "@evener/appwire-client";
import { useConnection } from "../ConnectionProvider";
import { workspaceSessionPath } from "../location";
import { isReady } from "../connectionDisplay";
import { createBoardController } from "../board/boardData";
import { type SearchScope, createSearchController, sessionResults } from "../board/boardSearch";
import { liveBands, liveRows, usualPlace } from "@evener/appwire-client/state/navigation";
import { BandHeader, BoardRow, Hairline } from "../board/BoardRow";
import { ResultRow } from "../board/SearchResults";
import { useBoardReadRetry } from "../board/useBoardReadRetry";
import { HeaderButton } from "../sheet/HeaderButton";
import { destructiveButton } from "../haptics";
import { SearchField } from "../sheet/SearchField";
import { SymbolView } from "expo-symbols";
import { allowFontScaling, useColors, useTextScale } from "../ui";
import { type SharedPayload } from "./sharePayload";

export interface ShareTargetSheetProps {
	navigation: {
		goBack(): void;
		setOptions?(options: object): void;
	};
	route: { params: { item: SharedPayload } };
	onChoose(hubId: string, path: string, item: SharedPayload): void;
	/** The sheet went away, chosen or not: the intake may offer the next share.
	 * This is the swipe-down path too, which no callback of its own reports. */
	onClosed?(): void;
	/** The share was explicitly discarded: its file goes and it is never
	 * offered again. */
	onDiscarded?(item: SharedPayload): void;
}

export function ShareTargetSheet({ navigation, route, onChoose, onClosed, onDiscarded }: ShareTargetSheetProps) {
	const { item } = route.params;
	const { activeProfile, client, state, fatal } = useConnection();
	const { palette } = useColors();
	const scale = useTextScale();
	const connected = isReady(state) && activeProfile !== null;
	const hubId = activeProfile?.id ?? "";
	// A sheet dismissed by a swipe unmounts with nothing else to say so.
	// The callback is read at unmount, so a parent's new inline callback on
	// every navigation render cannot release the intake while this sheet is up.
	const closed = useRef(onClosed);
	closed.current = onClosed;
	useEffect(() => () => closed.current?.(), []);

	// The live sessions, read exactly as the Board reads them.
	const [board] = useState(() => createBoardController());
	useEffect(() => () => board.dispose(), [board]);
	useEffect(() => {
		board.setClient(connected ? client : null);
	}, [board, connected, client]);
	const boardSnapshot = useSyncExternalStore(board.subscribe, board.getSnapshot);
	// The Board's own retry for a failed read, so an idle fleet that failed
	// once does not leave this list empty until something invalidates it.
	useBoardReadRetry(board, connected ? client : null, boardSnapshot);

	const [search] = useState(createSearchController);
	useEffect(() => () => search.dispose(), [search]);
	useEffect(() => {
		search.setClient(connected ? client : null);
	}, [search, connected, client]);
	const searchSnapshot = useSyncExternalStore(search.subscribe, search.getSnapshot);
	const [scope, setScope] = useState<SearchScope>("all");

	const bands = liveBands(boardSnapshot.live.rows, boardSnapshot.needsYou.rows, () => true);
	const rows = liveRows(bands);
	// Idle is the only quiet band; the rest are signal rows.
	const quiet = new Set(bands.idle.map((item) => item.row.ref));
	const usual = usualPlace(boardSnapshot.live.rows);

	function openSession(ref: string) {
		onChoose(hubId, workspaceSessionPath(ref), item);
	}

	function startNew() {
		onChoose(hubId, "/new", item);
	}

	function openResult(result: SearchResult) {
		openSession(result.ref);
	}

	/** Cancel drops the share, and only after asking: a swipe-down without a
	 * choice keeps it pending for the next wake. */
	function cancel() {
		const hasFiles = (item.files?.length ?? 0) > 0;
		const message =
			item.text.trim() === ""
				? "The files will not be added to any session."
				: hasFiles
					? "The text and files will not be added to any session."
					: "The text will not be added to any session.";
		Alert.alert("Discard this share?", message, [
			{ text: "Keep share", style: "cancel" },
			destructiveButton("Discard share", () => {
				onDiscarded?.(item);
				navigation.goBack();
			}),
		]);
	}

	/** The list's end asks for the next page when Live has one and nothing is
	 * already out. The same guards the Board pages with. */
	function reachedEnd({
		nativeEvent,
	}: {
		nativeEvent: {
			contentOffset: { y: number };
			contentSize: { height: number };
			layoutMeasurement: { height: number };
		};
	}) {
		const { contentOffset, contentSize, layoutMeasurement } = nativeEvent;
		if (contentOffset.y + layoutMeasurement.height < contentSize.height - 240) return;
		const page = boardSnapshot.live;
		if (searchSnapshot.query || !page.loaded || page.remaining === 0 || page.loading || page.stale || page.error)
			return;
		void board.loadMoreLive();
	}

	useLayoutEffect(() => {
		navigation.setOptions?.({
			headerLeft: () => <HeaderButton label="Cancel" onPress={cancel} />,
		});
	});

	return (
		<ScrollView
			style={{ flex: 1, backgroundColor: palette.canvas }}
			contentContainerStyle={{ paddingBottom: 24 }}
			keyboardShouldPersistTaps="handled"
			onScroll={reachedEnd}
			scrollEventThrottle={64}
		>
			{item.text.trim() === "" ? null : (
				<Text
					testID="share-text-preview"
					allowFontScaling={allowFontScaling}
					numberOfLines={4}
					style={{
						marginHorizontal: 16,
						marginTop: 16,
						fontSize: 15 * scale,
						lineHeight: 21 * scale,
						color: palette.inkMid,
					}}
				>
					{item.text}
				</Text>
			)}
			{item.files && item.files.length > 0 ? (
				<View testID="share-files-summary" style={{ marginHorizontal: 16, marginTop: 16, rowGap: 8 }}>
					{item.files.map((file) => (
						<View key={file.relPath} style={{ flexDirection: "row", alignItems: "center", columnGap: 12 }}>
							<Text
								allowFontScaling={allowFontScaling}
								numberOfLines={1}
								style={{ flexShrink: 1, fontSize: 15 * scale, color: palette.inkHi }}
							>
								{file.name}
							</Text>
							<Text
								allowFontScaling={allowFontScaling}
								style={{ marginLeft: "auto", fontSize: 13 * scale, color: palette.inkMid }}
							>
								{formatBytes(file.size)}
							</Text>
						</View>
					))}
				</View>
			) : null}
			<Pressable
				testID="share-new-session"
				accessibilityRole="button"
				accessibilityLabel="New session"
				accessibilityState={{ disabled: !activeProfile }}
				disabled={!activeProfile}
				onPress={startNew}
				style={({ pressed }) => ({
					minHeight: 48,
					marginTop: 16,
					paddingHorizontal: 16,
					flexDirection: "row",
					alignItems: "center",
					columnGap: 10,
					backgroundColor: pressed ? palette.pressed : palette.page,
					opacity: activeProfile ? 1 : 0.4,
				})}
			>
				<View style={{ width: 28, alignItems: "center" }}>
					<SymbolView name="plus" size={16 * scale} tintColor={palette.accentInk} />
				</View>
				<Text
					allowFontScaling={allowFontScaling}
					style={{ fontSize: 17 * scale, fontWeight: "600", color: palette.accentInk }}
				>
					New session
				</Text>
			</Pressable>
			<Hairline />
			<View style={{ marginHorizontal: 16, marginVertical: 8 }}>
				<SearchField label="Search sessions" value={searchSnapshot.query} onChangeText={search.setQuery} />
			</View>
			{!connected && !fatal ? (
				<Text
					allowFontScaling={allowFontScaling}
					style={{ marginHorizontal: 16, marginVertical: 12, fontSize: 15 * scale, color: palette.inkMid }}
				>
					Connect to a hub to choose a session. The share waits until you do.
				</Text>
			) : null}
			{boardSnapshot.error && !searchSnapshot.query ? (
				<Text
					testID="share-read-error"
					allowFontScaling={allowFontScaling}
					style={{ marginHorizontal: 16, marginVertical: 12, fontSize: 15 * scale, color: palette.inkMid }}
				>
					Couldn't read this hub's sessions. Trying again shortly.
				</Text>
			) : null}
			{searchSnapshot.query ? (
				<SearchHits
					scope={scope}
					onScope={setScope}
					snapshot={searchSnapshot}
					connected={connected}
					onOpen={openResult}
				/>
			) : (
				<>
					{rows.length ? <BandHeader text="LIVE" /> : null}
					{rows.map((item) => (
						<BoardRow
							key={item.row.ref}
							item={item}
							variant={quiet.has(item.row.ref) ? "quiet" : "signal"}
							moving={false}
							connected
							usual={usual}
							hostLabel={(hostId) => hostId}
							hasDraft={false}
							msSinceRead={null}
							now={Date.now()}
							onOpen={(row) => openSession(row.ref)}
						/>
					))}
				</>
			)}
		</ScrollView>
	);
}

function SearchHits({
	scope,
	onScope,
	snapshot,
	connected,
	onOpen,
}: {
	scope: SearchScope;
	onScope(scope: SearchScope): void;
	snapshot: ReturnType<ReturnType<typeof createSearchController>["getSnapshot"]>;
	connected: boolean;
	onOpen(result: SearchResult): void;
}) {
	const { palette } = useColors();
	const scale = useTextScale();
	if (snapshot.failed)
		return (
			<Text style={{ marginHorizontal: 16, marginVertical: 12, fontSize: 15 * scale, color: palette.inkMid }}>
				Couldn't search this hub's sessions.
			</Text>
		);
	if (!snapshot.results) return null;
	const results = sessionResults(snapshot.results, scope);
	return (
		<>
			<View style={{ flexDirection: "row", columnGap: 8, paddingHorizontal: 16, paddingVertical: 8 }}>
				{(["all", "live"] as const).map((name) => (
					<Pressable
						key={name}
						accessibilityRole="button"
						accessibilityLabel={name === "all" ? "All" : "Live"}
						accessibilityState={{ selected: scope === name }}
						onPress={() => onScope(name)}
					>
						<Text
							style={{
								fontSize: 14 * scale,
								fontWeight: "600",
								color: scope === name ? palette.accentInk : palette.inkHi,
							}}
						>
							{name === "all" ? "All" : "Live"}
						</Text>
					</Pressable>
				))}
			</View>
			<BandHeader text={`SESSIONS · ${countSearchMatches(results)}`} />
			{results.map((grouped) => (
				<ResultRow key={grouped.result.ref} row={grouped} connected={connected} onOpen={onOpen} />
			))}
		</>
	);
}
