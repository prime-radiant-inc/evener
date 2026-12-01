// A session that cannot accept a prompt offers its recovery action here.
import { Pressable, Text, View } from "react-native";
import { radius } from "../design/tokens";
import { allowFontScaling, useColors, useTextScale } from "../ui";

const COPY = {
	reconnectHarness: {
		text: "You can read this conversation now. Resume the harness to send a message.",
		button: "Resume harness",
		busy: "Resuming…",
	},
	restartNeeded: {
		text: "This session runs an older Evener. Restart it to pick up the hub's update.",
		button: "Restart session",
		busy: "Restarting…",
	},
} as const;

export function SessionNotice({
	kind,
	busy,
	disabled = false,
	error = null,
	onPress,
}: {
	kind: keyof typeof COPY;
	busy: boolean;
	/** Nothing could act on the press, such as while the hub is away. */
	disabled?: boolean;
	/** What went wrong last time. The button is how to try again, so the line
	 * offers nothing of its own. */
	error?: string | null;
	onPress: () => void;
}) {
	const { palette } = useColors();
	const scale = useTextScale();
	const copy = COPY[kind];
	const label = busy ? copy.busy : copy.button;
	const off = busy || disabled;
	return (
		<View testID={`session-notice:${kind}`} style={{ paddingHorizontal: 16, paddingVertical: 12, gap: 12 }}>
			<Text
				allowFontScaling={allowFontScaling}
				style={{ color: palette.inkHi, fontSize: 15 * scale, lineHeight: 20 * scale }}
			>
				{copy.text}
			</Text>
			{error ? (
				<Text
					testID="session-notice-error"
					accessibilityRole="alert"
					allowFontScaling={allowFontScaling}
					style={{ color: palette.dangerInk, fontSize: 13 * scale, lineHeight: 18 * scale }}
				>
					{error}
				</Text>
			) : null}
			<Pressable
				accessibilityRole="button"
				accessibilityLabel={label}
				accessibilityState={{ disabled: off, busy }}
				disabled={off}
				onPress={onPress}
				style={({ pressed }) => ({
					alignSelf: "flex-start",
					minHeight: 44,
					justifyContent: "center",
					paddingHorizontal: 16,
					borderRadius: radius.capsule,
					backgroundColor: palette.accentFill,
					opacity: off ? 0.5 : pressed ? 0.7 : 1,
				})}
			>
				<Text
					allowFontScaling={allowFontScaling}
					style={{ color: palette.onFill, fontSize: 17 * scale, lineHeight: 24 * scale, fontWeight: "600" }}
				>
					{label}
				</Text>
			</Pressable>
		</View>
	);
}
