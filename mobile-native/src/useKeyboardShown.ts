import { useEffect, useState, useSyncExternalStore } from "react";
import { Keyboard, Platform } from "react-native";
import type { ComposerFocus } from "./session/composerFocus";

/** Whether the software keyboard is up. iOS says so as the keyboard starts
 * to move, so a layout that answers it changes in that first frame, while
 * the Session's avoiding view (react-native-keyboard-controller) moves with
 * the keyboard frame by frame. Android says so once the keyboard has moved. */
export function useKeyboardShown(): boolean {
	// A screen that mounts with the keyboard already up starts from that.
	const [shown, setShown] = useState(() => Keyboard.isVisible());
	useEffect(() => {
		const ios = Platform.OS === "ios";
		const subscriptions = [
			Keyboard.addListener(ios ? "keyboardWillShow" : "keyboardDidShow", () => setShown(true)),
			Keyboard.addListener(ios ? "keyboardWillHide" : "keyboardDidHide", () => setShown(false)),
		];
		return () => {
			for (const subscription of subscriptions) subscription.remove();
		};
	}, []);
	return shown;
}

/** Whether you're typing in the composer: the keyboard is up and the
 * composer's field has focus (`focus`, which the Composer reports), whatever
 * else is open, such as the find bar. While you type, what crowds the
 * transcript folds or steps aside: Next, the header's chips and note, a
 * question's options.
 *
 * Each of those calls this itself, so the keyboard and the focus coming and
 * going re-render only them. A screen-wide render as the keyboard starts to
 * rise would re-render the transcript's cells, and Reanimated holds its own
 * commits while React commits, stalling the keyboard controller's per-frame
 * padding for as long as that takes (#3247). */
export function useComposerTyping(focus: ComposerFocus): boolean {
	const focused = useSyncExternalStore(focus.subscribe, focus.getSnapshot);
	return useKeyboardShown() && focused;
}

/** How far the software keyboard covers the bottom of the window: the Duo
 * edge rail adds this to its bottom offset so the composer's keyboard cannot
 * bury its controls, the way the Home Screen gutter lifts by its
 * `--keyboard-inset`. */
export function useKeyboardInset(): number {
	// A layout that mounts with the keyboard already up — folding a Duo to
	// the cover keeps the keyboard open across the layout switch — starts
	// from the keyboard's current frame, the way useKeyboardShown starts
	// from Keyboard.isVisible().
	const [inset, setInset] = useState(() => Keyboard.metrics()?.height ?? 0);
	useEffect(() => {
		const ios = Platform.OS === "ios";
		const subscriptions = [
			Keyboard.addListener(ios ? "keyboardWillShow" : "keyboardDidShow", (event) =>
				setInset(event.endCoordinates.height),
			),
			Keyboard.addListener(ios ? "keyboardWillHide" : "keyboardDidHide", () => setInset(0)),
		];
		return () => {
			for (const subscription of subscriptions) subscription.remove();
		};
	}, []);
	return inset;
}
