import { useNavigation } from "@react-navigation/native";
import type { NativeStackHeaderItemButton, NativeStackNavigationProp } from "@react-navigation/native-stack";
import { type SFSymbol, SymbolView } from "expo-symbols";
import { useLayoutEffect } from "react";
import { Pressable, StyleSheet, Text, View } from "react-native";
import { GlassControlGroup } from "../design/GlassControlGroup";
import { type Palette, radius } from "../design/tokens";
import type { Routes } from "../screens";

export interface SessionHeaderState {
	id: string;
	sessionRef?: string;
	title: string;
	leading: "back" | "sessions" | null;
	back?: boolean;
	needsYou: number;
	collapsed: boolean;
	height: number;
	split?: boolean;
}

export function isNeedsYouCount(value: unknown): value is number {
	return typeof value === "number" && Number.isSafeInteger(value) && value >= 0;
}

export function isSessionHeader(value: unknown): value is SessionHeaderState {
	if (!value || typeof value !== "object") return false;
	const header = value as Partial<SessionHeaderState>;
	return (
		typeof header.id === "string" &&
		header.id.length > 0 &&
		(header.sessionRef === undefined || typeof header.sessionRef === "string") &&
		typeof header.title === "string" &&
		(header.leading === "back" || header.leading === "sessions" || header.leading === null) &&
		(header.back === undefined || typeof header.back === "boolean") &&
		isNeedsYouCount(header.needsYou) &&
		typeof header.collapsed === "boolean" &&
		typeof header.height === "number" &&
		Number.isFinite(header.height) &&
		header.height > 0 &&
		(header.split === undefined || typeof header.split === "boolean")
	);
}

const readerControls = {
	back: { symbol: "chevron.backward", label: "Back" },
	sessions: { symbol: "sidebar.leading", label: "Sessions" },
	find: { symbol: "magnifyingglass", label: "Search" },
	overview: { symbol: "sidebar.trailing", label: "Overview" },
} as const satisfies Record<string, { symbol: SFSymbol; label: string }>;
export type HeaderAction = keyof typeof readerControls;

const controls = {
	back: { action: "back", ...readerControls.back },
	sessions: { action: "sessions", ...readerControls.sessions },
	find: { action: "find", ...readerControls.find },
	search: { action: "search", ...readerControls.find },
	overview: { action: "overview", ...readerControls.overview },
	open: { action: "open", ...readerControls.sessions },
	board: { action: "board", ...readerControls.sessions, label: "Board" },
	hideSessions: { action: "close", ...readerControls.sessions, label: "Hide Sessions" },
	hideOverview: { action: "close", ...readerControls.overview, label: "Hide Overview" },
	newSession: { action: "newSession", symbol: "plus", label: "New session" },
	hubs: { action: "hubs", symbol: "server.rack", label: "Hubs on this iPhone" },
	settings: { action: "settings", symbol: "gearshape", label: "Settings" },
} as const satisfies Record<string, { action: string; symbol: SFSymbol; label: string }>;
type EdgeControl = keyof typeof controls;
export type EdgeAction = (typeof controls)[EdgeControl]["action"];

const listTrailing = ["newSession", "hubs", "settings"] as const;
const inspectionActions = ["find", "overview"] as const;
const inspectionBackActions = ["back", "find", "overview"] as const;
const overviewTrailing = ["hideOverview"] as const;
const backTrailing = ["back"] as const;
const backSearchTrailing = ["back", "search"] as const;
const searchTrailing = ["search"] as const;
const emptyTrailing = [] as const;
export type SessionsToolbar =
	| { id: string; mode: "list" }
	| { id: string; mode: "launcher"; search?: boolean }
	| { id: string; mode: "overview"; needsYou: number }
	| {
			id: string;
			mode: "navigation";
			back: boolean;
			destination: "open" | "board" | null;
			needsYou: number;
			search?: boolean;
	  };

/** The count a control's badge shows: capped where the web Badge widget
 * caps (99+), so the pill keeps a fixed footprint while the spoken label
 * carries the true count. */
function badgeCount(count: number): string {
	return count > 99 ? "99+" : String(count);
}

interface HeaderProps {
	header: SessionHeaderState;
	palette: Palette;
	onAction(id: string, action: HeaderAction): void;
}

function navigationTrailing(back: boolean, search: boolean): readonly EdgeControl[] {
	if (back && search) return backSearchTrailing;
	if (back) return backTrailing;
	if (search) return searchTrailing;
	return emptyTrailing;
}

function edgeControls(
	header: SessionHeaderState | null,
	toolbar: SessionsToolbar | null,
): { leading: EdgeControl | null | undefined; trailing: readonly EdgeControl[]; needsYou: number } {
	if (!toolbar)
		return {
			leading: header?.leading,
			trailing: header?.back ? inspectionBackActions : inspectionActions,
			needsYou: header?.needsYou ?? 0,
		};
	if (toolbar.mode === "overview")
		return { leading: "sessions", trailing: overviewTrailing, needsYou: toolbar.needsYou };
	if (toolbar.mode === "list") return { leading: "hideSessions", trailing: listTrailing, needsYou: 0 };
	if (toolbar.mode === "launcher")
		return { leading: "open", trailing: toolbar.search ? searchTrailing : emptyTrailing, needsYou: 0 };
	return {
		leading: toolbar.destination,
		trailing: navigationTrailing(toolbar.back, toolbar.search === true),
		needsYou: toolbar.needsYou,
	};
}

function headerControl(control: EdgeControl, needsYou: number) {
	const { action, symbol, label } = controls[control];
	const count = action === "sessions" || action === "open" || action === "board" ? needsYou : 0;
	const spoken = count ? `${label}, ${count} ${count === 1 ? "needs" : "need"} you` : label;
	return { action, symbol, label, count, spoken };
}

export function EdgeSessionToolbar({
	header,
	sessionsToolbar,
	palette,
	onAction,
}: {
	header: SessionHeaderState | null;
	sessionsToolbar: SessionsToolbar | null;
	palette: Palette;
	onAction(id: string | null, action: EdgeAction): void;
}) {
	const id = sessionsToolbar?.id ?? header?.id ?? null;
	const { leading, trailing, needsYou } = edgeControls(header, sessionsToolbar);
	const navigation = useNavigation<NativeStackNavigationProp<Routes, "Workspace">>();
	useLayoutEffect(() => {
		function button(control: EdgeControl): NativeStackHeaderItemButton {
			const { action, symbol, label, spoken, count } = headerControl(control, needsYou);
			return {
				type: "button",
				label,
				accessibilityLabel: spoken,
				icon: { type: "sfSymbol", name: symbol },
				badge: count ? { value: count } : undefined,
				onPress: () => onAction(id, action),
			};
		}
		navigation.setOptions({
			headerShown: true,
			headerTransparent: true,
			headerBackVisible: false,
			// The session title belongs to its reader column when the buttons move to the edge.
			headerTitle: "",
			headerStyle: { backgroundColor: "transparent" },
			headerTintColor: palette.inkHi,
			unstable_headerLeftItems: () => (leading ? [button(leading)] : []),
			unstable_headerRightItems: () => trailing.map(button),
		});
	}, [id, leading, trailing, needsYou, palette.inkHi, onAction, navigation]);
	useLayoutEffect(() => () => navigation.setOptions({ headerShown: false }), [navigation]);
	return null;
}

export function SessionHeader({ header, glass, palette, onAction }: HeaderProps & { glass: boolean }) {
	function control(action: HeaderAction) {
		const { symbol, count, spoken } = headerControl(action, header.needsYou);
		return (
			<Pressable
				accessibilityRole="button"
				accessibilityLabel={spoken}
				accessibilityShowsLargeContentViewer
				accessibilityLargeContentTitle={spoken}
				onPress={() => onAction(header.id, action)}
				style={({ pressed }) => [styles.button, { opacity: pressed ? 0.55 : 1 }]}
			>
				<View>
					<SymbolView name={symbol} size={19} weight="semibold" tintColor={palette.inkHi} />
					{count > 0 && (
						<Text
							allowFontScaling={false}
							style={[styles.badge, { color: palette.attentionInk, backgroundColor: palette.attentionBg }]}
						>
							{badgeCount(count)}
						</Text>
					)}
				</View>
			</Pressable>
		);
	}
	let leadingMark: React.ReactNode = null;
	if (!header.collapsed) {
		leadingMark = (
			<View
				testID="native-topbar-mark"
				accessibilityElementsHidden
				importantForAccessibility="no-hide-descendants"
				style={[styles.mark, { backgroundColor: palette.accentFill }]}
			>
				<View style={[styles.markBar, { backgroundColor: palette.onFill }]} />
				<View style={[styles.markBar, { backgroundColor: palette.onFill }]} />
			</View>
		);
	} else if (header.leading) {
		leadingMark = <View pointerEvents="none" style={styles.mark} />;
	}
	return (
		<View
			pointerEvents="box-none"
			style={[
				styles.header,
				{
					height: header.height,
					backgroundColor: header.collapsed ? "transparent" : palette.surface,
				},
			]}
		>
			<View pointerEvents="box-none" style={styles.leadingCluster}>
				{leadingMark}
				{header.leading && (
					<GlassControlGroup glass={glass} palette={palette}>
						{control(header.leading)}
					</GlassControlGroup>
				)}
			</View>
			{!header.collapsed && (
				<Text accessibilityRole="header" numberOfLines={1} style={[styles.title, { color: palette.inkHi }]}>
					{header.title}
				</Text>
			)}
			<GlassControlGroup glass={glass} palette={palette}>
				{control("find")}
				{control("overview")}
			</GlassControlGroup>
		</View>
	);
}

const styles = StyleSheet.create({
	header: {
		position: "absolute",
		top: 0,
		left: 0,
		right: 0,
		flexDirection: "row",
		alignItems: "center",
		justifyContent: "space-between",
		paddingLeft: 16,
		paddingRight: 8,
		gap: 8,
	},
	leadingCluster: { flexDirection: "row", alignItems: "center", gap: 8 },
	mark: {
		width: 24,
		height: 24,
		borderRadius: 6,
		alignItems: "center",
		justifyContent: "center",
		gap: 3,
	},
	markBar: { width: 12, height: 2, borderRadius: 1 },
	title: { flex: 1, fontSize: 17, fontWeight: "600" },
	button: {
		alignItems: "center",
		justifyContent: "center",
		minWidth: 44,
		minHeight: 44,
		paddingHorizontal: 9,
	},
	// The needs-you count rides the icon's top-right corner the way the web
	// IconButton's cornerBadge does (iconbutton.module.css): a 20px capsule
	// overhanging the glyph box, not an inline pill that widens the control.
	badge: {
		position: "absolute",
		top: -4,
		right: -4,
		minWidth: 20,
		height: 20,
		alignItems: "center",
		justifyContent: "center",
		paddingHorizontal: 4,
		borderRadius: radius.capsule,
		overflow: "hidden",
		fontSize: 12,
		fontWeight: "500",
		fontVariant: ["tabular-nums"],
	},
});
