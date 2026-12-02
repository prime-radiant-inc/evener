import { GlassView } from "expo-glass-effect";
import type { ReactNode } from "react";
import { StyleSheet, View } from "react-native";
import { type Palette, radius } from "./tokens";

export function GlassControlGroup({
	glass,
	palette,
	vertical,
	children,
}: {
	glass: boolean;
	palette: Palette;
	/** The Duo edge rail stacks its controls in a column; the header groups
	 * its controls in a row. */
	vertical?: boolean;
	children: ReactNode;
}) {
	const shape = {
		flexDirection: vertical ? ("column" as const) : ("row" as const),
		alignItems: "center",
		borderRadius: radius.capsule,
	} as const;
	return glass ? (
		<GlassView glassEffectStyle="regular" colorScheme={palette.scheme} isInteractive style={shape}>
			{children}
		</GlassView>
	) : (
		<View
			style={[
				shape,
				{ backgroundColor: palette.inset, borderColor: palette.edgeStrong, borderWidth: StyleSheet.hairlineWidth },
			]}
		>
			{children}
		</View>
	);
}
