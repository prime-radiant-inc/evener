import type { ACPPermission } from "@evener/appwire-client";
import { useState } from "react";
import { View } from "react-native";
import { Button } from "../sheet/Grouped";
import { Copy, ErrorMessage, useColors } from "../ui";
import { DockBody } from "./DockBody";
import { dockCard } from "./dockCard";

export function ACPPermissionDock({
	card,
	decide,
}: {
	card: ACPPermission;
	decide: ((optionId: string) => Promise<unknown>) | null;
}) {
	const { palette } = useColors();
	const [sent, setSent] = useState(false);
	const [error, setError] = useState<string | null>(null);
	async function select(optionId: string) {
		if (!decide || sent) return;
		setSent(true);
		setError(null);
		try {
			await decide(optionId);
		} catch (err) {
			setError(err instanceof Error ? err.message : String(err));
			setSent(false);
		}
	}
	return (
		<View style={{ ...dockCard(palette), padding: 16 }}>
			<DockBody contentContainerStyle={{ gap: 8 }}>
				<Copy>{card.title || "ACP permission"}</Copy>
				{card.options.map((option) => (
					<Button
						key={option.optionId}
						label={option.name}
						disabled={!decide || sent}
						onPress={() => void select(option.optionId)}
					/>
				))}
				<ErrorMessage message={error} />
			</DockBody>
		</View>
	);
}
