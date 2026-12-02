import { useEffect, useState } from "react";
import { Keyboard } from "react-native";

/** How far the software keyboard covers the bottom of the window, so the Duo
 * edge rail lifts clear of it the way the Home Screen gutter lifts by its
 * `--keyboard-inset`: the composer's keyboard must not bury the rail's
 * controls while you type. */
export function useKeyboardInset(): number {
	const [inset, setInset] = useState(0);
	useEffect(() => {
		const subscriptions = [
			Keyboard.addListener("keyboardWillShow", (event) => setInset(event.endCoordinates.height)),
			Keyboard.addListener("keyboardWillHide", () => setInset(0)),
		];
		return () => {
			for (const subscription of subscriptions) subscription.remove();
		};
	}, []);
	return inset;
}
