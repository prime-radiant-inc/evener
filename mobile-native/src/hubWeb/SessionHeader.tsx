import { type SFSymbol, SymbolView } from "expo-symbols";
import { memo, useMemo } from "react";
import { Pressable, StyleSheet, Text, View } from "react-native";
import { GlassControlGroup } from "../design/GlassControlGroup";
import { type Palette, radius } from "../design/tokens";
import { allowFontScaling } from "../ui";
import { useKeyboardInset } from "../useKeyboardShown";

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
	newSession: { action: "newSession", symbol: "plus", label: "New session" },
	hubs: { action: "hubs", symbol: "server.rack", label: "Hubs on this iPhone" },
	settings: { action: "settings", symbol: "gearshape", label: "Settings" },
} as const satisfies Record<string, { action: string; symbol: SFSymbol; label: string }>;
type EdgeControl = keyof typeof controls;
/** The bridge actions a control can dispatch. `close` belongs to the drawer
 * and Overview toggles while their surface is open; no control carries it as
 * its own action. */
export type EdgeAction = (typeof controls)[EdgeControl]["action"] | "close";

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

/** Where the badge's display caps, the same place the web Badge widget caps
 * (its COUNT_CAP), so the pill keeps a fixed footprint while the spoken
 * label carries the true count. */
const COUNT_CAP = 99;

function badgeCount(count: number): string {
	return count > COUNT_CAP ? `${COUNT_CAP}+` : String(count);
}

function headerControl(control: EdgeControl, needsYou: number) {
	const { action, symbol, label } = controls[control];
	const count = action === "sessions" || action === "open" || action === "board" ? needsYou : 0;
	const spoken = count ? `${label}, ${count} ${count === 1 ? "needs" : "need"} you` : label;
	return { symbol, count, spoken };
}

/** One control of the header's shared glyph buttons: the SF Symbol, its
 * spoken label, the needs-you count riding the control's corner, and, for a
 * surface toggle, the pressed state the Home Screen gutter shows on the
 * same slot. Memoized on stable props (the bridge's id and action travel as
 * primitives beside the stable dispatch callback), so the rail and header
 * re-render only when something they show changes. */
const GlyphControl = memo(function GlyphControl({
	symbol,
	spoken,
	count,
	pressed,
	palette,
	id,
	action,
	onAction,
}: {
	symbol: SFSymbol;
	spoken: string;
	count: number;
	/** A toggle slot carries this even while closed, so its state reads like
	 * the web's aria-pressed toggle; momentary actions leave it unset. */
	pressed?: boolean;
	palette: Palette;
	id: string | null;
	action: EdgeAction;
	onAction(id: string | null, action: EdgeAction): void;
}) {
	return (
		<Pressable
			testID={action === "newSession" ? "workspace-new-session" : undefined}
			accessibilityRole="button"
			accessibilityLabel={spoken}
			accessibilityState={pressed === undefined ? undefined : { selected: pressed }}
			accessibilityShowsLargeContentViewer
			accessibilityLargeContentTitle={spoken}
			onPress={() => onAction(id, action)}
			style={({ pressed: down }) => [
				styles.button,
				pressed ? [styles.toggle, { backgroundColor: palette.pressed }] : null,
				{ opacity: down ? 0.55 : 1 },
			]}
		>
			<SymbolView name={symbol} size={19} weight="semibold" tintColor={palette.inkHi} />
			{count > 0 && (
				<Text
					allowFontScaling={allowFontScaling}
					style={[styles.badge, { color: palette.attentionInk, backgroundColor: palette.attentionBg }]}
				>
					{badgeCount(count)}
				</Text>
			)}
		</Pressable>
	);
});

/** One slot of the Duo edge rail: the control it renders and — for a surface
 * toggle — whether that surface is open. A toggle carries its closed state
 * too, the way the Home Screen gutter's aria-pressed toggle does; momentary
 * actions leave it unset. An open toggle dispatches the bridge's close
 * action while keeping its own icon and label. */
interface RailSlot {
	control: EdgeControl;
	pressed: boolean | undefined;
}

function slot(control: EdgeControl, pressed?: boolean): RailSlot {
	return { control, pressed };
}

function slotAction({ control, pressed }: RailSlot): EdgeAction {
	return pressed ? "close" : controls[control].action;
}

/** The Duo edge rail's slots, top to bottom — the same order the Home Screen
 * `EdgeGutterRail` renders: the Sessions/Board toggle stays bottom-most
 * across every mode, Overview stacks directly above it in conversation and
 * Overview modes, Search above that, and Back on top. */
function edgeRail(
	header: SessionHeaderState | null,
	toolbar: SessionsToolbar | null,
): { slots: RailSlot[]; needsYou: number } {
	if (!toolbar) {
		const slots: RailSlot[] = [];
		if (header?.back || header?.leading === "back") slots.push(slot("back"));
		slots.push(slot("find"), slot("overview", false));
		if (header?.leading === "sessions") slots.push(slot("sessions", false));
		return { slots, needsYou: header?.needsYou ?? 0 };
	}
	if (toolbar.mode === "overview")
		return { slots: [slot("overview", true), slot("sessions", false)], needsYou: toolbar.needsYou };
	if (toolbar.mode === "list")
		return {
			slots: [slot("newSession"), slot("hubs"), slot("settings"), slot("sessions", true)],
			needsYou: 0,
		};
	if (toolbar.mode === "launcher")
		return { slots: [...(toolbar.search ? [slot("search")] : []), slot("open", false)], needsYou: 0 };
	const slots: RailSlot[] = [];
	if (toolbar.back) slots.push(slot("back"));
	if (toolbar.search) slots.push(slot("search"));
	if (toolbar.destination) slots.push(slot(toolbar.destination, false));
	return { slots, needsYou: toolbar.needsYou };
}

/** The rail's spacing above whatever it must clear — the Home Screen
 * gutter's own `--space-3`, added on top of the window's bottom safe-area
 * inset or the keyboard's lift. */
const RAIL_BOTTOM_INSET = 12;

export function EdgeSessionToolbar({
	header,
	sessionsToolbar,
	palette,
	edge,
	glass,
	bottomInset,
	onAction,
}: {
	header: SessionHeaderState | null;
	sessionsToolbar: SessionsToolbar | null;
	palette: Palette;
	/** The reserved side edge the rail owns: which side of the screen, and
	 * the safe-area inset width it may span. */
	edge: { side: "left" | "right"; width: number };
	glass: boolean;
	/** The window's bottom safe-area inset: with the keyboard dismissed the
	 * rail clears the home-indicator band by it, the way the Home Screen
	 * rail reads --dock-clearance; the keyboard's lift replaces it while
	 * typing. */
	bottomInset: number;
	onAction(id: string | null, action: EdgeAction): void;
}) {
	const id = sessionsToolbar?.id ?? header?.id ?? null;
	const { slots, needsYou } = useMemo(() => edgeRail(header, sessionsToolbar), [header, sessionsToolbar]);
	const keyboardInset = useKeyboardInset();
	return (
		<View
			testID="native-edge-rail"
			pointerEvents="box-none"
			style={[
				styles.rail,
				edge.side === "left" ? styles.railLeft : styles.railRight,
				{ width: edge.width, bottom: RAIL_BOTTOM_INSET + Math.max(bottomInset, keyboardInset) },
			]}
		>
			<GlassControlGroup vertical glass={glass} palette={palette}>
				{slots.map((rail) => {
					const { symbol, count, spoken } = headerControl(rail.control, needsYou);
					return (
						<GlyphControl
							key={rail.control}
							symbol={symbol}
							spoken={spoken}
							count={count}
							pressed={rail.pressed}
							palette={palette}
							id={id}
							action={slotAction(rail)}
							onAction={onAction}
						/>
					);
				})}
			</GlassControlGroup>
		</View>
	);
}

interface HeaderProps {
	header: SessionHeaderState;
	palette: Palette;
	onAction(id: string, action: HeaderAction): void;
}

export function SessionHeader({ header, glass, palette, onAction }: HeaderProps & { glass: boolean }) {
	function control(action: HeaderAction) {
		const { symbol, count, spoken } = headerControl(action, header.needsYou);
		return (
			<GlyphControl
				symbol={symbol}
				spoken={spoken}
				count={count}
				palette={palette}
				id={header.id}
				action={action}
				onAction={onAction}
			/>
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
	// A pressed surface toggle: the pressed wash the web shows on the same
	// slot — distinct from the opaque group's inset fill, so the selection
	// stays visible under Reduce Transparency. No overflow clipping, so the
	// corner badge still overhangs.
	toggle: { borderRadius: radius.capsule },
	// The Duo edge rail: pinned to the bottom of the reserved side edge, the
	// native twin of the Home Screen EdgeGutterRail (edgeGutterRail.module.css):
	// one vertical cluster centered within the side gutter's width.
	rail: {
		position: "absolute",
		alignItems: "center",
	},
	railLeft: { left: 0 },
	railRight: { right: 0 },
	// The needs-you count rides the control's top-right corner the way the
	// web IconButton's badge does (iconbutton.module.css .badgedButton): a
	// 20px capsule overhanging the button frame, not the glyph box and not
	// an inline pill that widens the control.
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
