import { GlassView } from "expo-glass-effect";
import type { ReactNode } from "react";
import { StyleSheet, View } from "react-native";
import { type Palette, radius } from "./tokens";

// Module-level so every render hands the native view the same style identity.
const rowShape = { flexDirection: "row", alignItems: "center", borderRadius: radius.capsule } as const;
// The Duo edge rail stacks its controls in a column; the header groups its
// controls in a row.
const columnShape = { flexDirection: "column", alignItems: "center", borderRadius: radius.capsule } as const;

export function GlassControlGroup({
	glass,
	palette,
	vertical,
	children,
}: {
	glass: boolean;
	palette: Palette;
	vertical?: boolean;
	children: ReactNode;
}) {
	const shape = vertical ? columnShape : rowShape;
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
