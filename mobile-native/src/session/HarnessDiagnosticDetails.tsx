import type { HarnessDiagnostic } from "@evener/appwire-client";
import { useState } from "react";
import { ScrollView, Text, View } from "react-native";
import { typeRoles } from "../design/tokens";
import { Button } from "../sheet/Grouped";
import { allowFontScaling, Copy, useColors, useTextScale } from "../ui";

const REPORT_MAX_HEIGHT = 220;

/** Why a harness launch failed: the headline and next step always show, and
 * the hub-rendered report (the text Settings shows) stays behind a toggle
 * because it can carry the harness's own output. */
export function HarnessDiagnosticDetails({
	diagnostic,
	text,
	testID,
}: {
	diagnostic: HarnessDiagnostic;
	text: string;
	testID?: string;
}) {
	const { palette } = useColors();
	const scale = useTextScale();
	const [open, setOpen] = useState(false);
	return (
		<View testID={testID} style={{ flexShrink: 1, gap: 4, paddingHorizontal: 16 }}>
			<Copy color={palette.inkHi}>{diagnostic.headline}</Copy>
			<Copy muted>{diagnostic.nextStep}</Copy>
			{text !== "" ? (
				<>
					<Button
						text
						quiet
						expanded={open}
						label={open ? "Hide diagnostics" : "Show diagnostics"}
						onPress={() => setOpen(!open)}
					/>
					{open ? (
						<ScrollView
							testID={testID ? `${testID}-scroll` : undefined}
							style={{ flexShrink: 1, maxHeight: REPORT_MAX_HEIGHT }}
							nestedScrollEnabled
						>
							<Text
								selectable
								allowFontScaling={allowFontScaling}
								testID={testID ? `${testID}-text` : undefined}
								style={{
									...typeRoles.machine,
									fontSize: typeRoles.machine.fontSize * scale,
									lineHeight: typeRoles.machine.lineHeight * scale,
									color: palette.inkMid,
								}}
							>
								{text}
							</Text>
						</ScrollView>
					) : null}
				</>
			) : null}
		</View>
	);
}
