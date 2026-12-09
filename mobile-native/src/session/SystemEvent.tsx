// A system event in the transcript (spec 8.2): a diamond in a 16pt gutter and
// the event in 13pt ink-low, two lines at most until tapped — its text, and a
// warning's hint beneath when it has one, two lines each. A labelled event
// (a steering notice, or the Session details group) shows its label with a
// chevron and opens to what it says.
import { SymbolView } from "expo-symbols";
import type { ReactNode } from "react";
import { type LayoutChangeEvent, Pressable, Text, View } from "react-native";
import { scaledType } from "../design/tokens";
import { useReadingType } from "../display/displayContext";
import { allowFontScaling, useColors, useTextScale } from "../ui";

/** The diamond in a system event's 16pt gutter. */
export function SystemEventMark() {
	const { palette } = useColors();
	const scale = useTextScale();
	return (
		<View style={{ width: 16 }}>
			<SymbolView name="diamond" tintColor={palette.inkLow} size={8 * scale} />
		</View>
	);
}

export function SystemEvent({
	label,
	text,
	hint,
	expanded,
	onToggle,
	onBodyLayout,
	prose = false,
	children,
}: {
	/** Shown in place of the text until opened. */
	label?: string;
	text?: string;
	/** A warning's what-to-do, a quiet second line under the text. */
	hint?: string;
	expanded: boolean;
	onToggle: () => void;
	/** Render the event line in the agent-message prose role rather than 13pt sans. */
	prose?: boolean;
	/** Where the opened body starts in this event, so a caller measuring its
	 * children can place them against the transcript cell. */
	onBodyLayout?: (y: number) => void;
	/** What opens under a labelled event, when it isn't plain text. */
	children?: ReactNode;
}) {
	const { palette } = useColors();
	const scale = useTextScale();
	const reading = useReadingType();
	const quiet = { fontSize: 13 * scale, lineHeight: 18 * scale, color: palette.inkLow };
	const lineStyle = prose ? { ...scaledType(reading.agentProse, scale), color: palette.inkLow } : quiet;
	// A labelled event folds, a hint expands, and a clamped line unfolds:
	// only an unclamped prose line with neither (a quiet yield's note) has
	// nothing to toggle, so it renders as static text rather than a button
	// whose press does nothing.
	const toggleable = label !== undefined || hint !== undefined || !prose;
	// A long label truncates to one line so its chevron stays in view; the
	// button's accessibility label still says it in full. Quiet-yield prose
	// notices never clamp their line count so the full update stays readable.
	const line = label ? (
		<View style={{ flexDirection: "row", alignItems: "center", gap: 4 }}>
			<Text
				allowFontScaling={allowFontScaling}
				numberOfLines={prose ? undefined : 1}
				style={{ ...lineStyle, flexShrink: 1 }}
			>
				{label}
			</Text>
			<SymbolView name={expanded ? "chevron.down" : "chevron.right"} tintColor={palette.inkLow} size={10 * scale} />
		</View>
	) : (
		<>
			<Text
				allowFontScaling={allowFontScaling}
				numberOfLines={prose || expanded ? undefined : 2}
				style={lineStyle}
				// A static row exists to be read and copied; a toggleable line keeps
				// its long-press free for the press that expands it.
				selectable={!toggleable}
			>
				{text}
			</Text>
			{hint ? (
				<Text allowFontScaling={allowFontScaling} numberOfLines={expanded ? undefined : 2} style={quiet}>
					{hint}
				</Text>
			) : null}
		</>
	);
	const row = (
		<>
			<SystemEventMark />
			<View style={{ flex: 1, minWidth: 0 }}>{line}</View>
		</>
	);
	return (
		<View>
			{toggleable ? (
				<Pressable
					accessibilityRole="button"
					accessibilityLabel={label ?? [text, hint].filter(Boolean).join("\n")}
					accessibilityState={{ expanded }}
					onPress={onToggle}
					style={{ flexDirection: "row", alignItems: "center", minHeight: 44 }}
				>
					{row}
				</Pressable>
			) : (
				<View style={{ flexDirection: "row", alignItems: "center" }}>{row}</View>
			)}
			{label && expanded ? (
				<View
					testID="system-event-body"
					style={{ paddingLeft: 16, gap: 4 }}
					{...(onBodyLayout === undefined
						? {}
						: { onLayout: (event: LayoutChangeEvent) => onBodyLayout(event.nativeEvent.layout.y) })}
				>
					{children ?? (
						<Text allowFontScaling={allowFontScaling} style={quiet}>
							{text}
						</Text>
					)}
				</View>
			) : null}
		</View>
	);
}
