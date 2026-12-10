// The Session's one Send and the tray's Stop, on the real ConversationScreen:
// what a person presses, and which requests reach the hub through the durable
// runtime. Only native edges are mocked, as in
// ConversationScreen.recovery.test.tsx.
import { act, type ReactTestRenderer } from "react-test-renderer";
import { expect, vi } from "vitest";
import { markers } from "./markerTestUtils";
import { pressable, settle } from "./renderNative.testkit";

export async function advanceFakeTimers(ms: number) {
	await act(async () => {
		await vi.advanceTimersByTimeAsync(ms);
	});
}

export async function press(tree: ReactTestRenderer, label: string) {
	const target = pressable(tree, label);
	if (!target) throw new Error(`no pressable labelled ${label}`);
	expect(target.props.accessibilityState).toMatchObject({ disabled: false });
	act(() => target.props.onPress());
	await settle();
}

/** What the session's toasts say happened, by kind. */
export function toasts(tree: ReactTestRenderer): string[] {
	return markers(tree, "toast");
}

/** Why the composer's last action failed, by reason. */
export function actionErrors(tree: ReactTestRenderer): string[] {
	return markers(tree, "action-error");
}

/** Every ghost on the screen, by state. */
export function ghostStates(tree: ReactTestRenderer): string[] {
	return markers(tree, "ghost");
}

/** Whether the screen says a steer failed: its toast, or a refused ghost. */
export function saysSteerFailed(tree: ReactTestRenderer): boolean {
	return toasts(tree).some((kind) => kind.startsWith("steer:")) || ghostStates(tree).includes("refused");
}

/** A settled turn: your ask, then the agent's reply. */
export function askReplyTurn(id: string, ask = `ask ${id}`, reply = `reply ${id}`) {
	return {
		id,
		status: "completed",
		itemsView: "default",
		items: [
			{ id: `u-${id}`, turnId: id, type: "userMessage", status: "completed", text: ask },
			{ id: `a-${id}`, turnId: id, type: "agentMessage", status: "completed", text: reply },
		],
	};
}

/** The transcript's list: the one flat list holding the session's rows. */
export function transcriptList(tree: ReactTestRenderer) {
	return tree.root.findAll(
		(node) =>
			typeof node.type === "function" && Array.isArray(node.props.data) && typeof node.props.renderItem === "function",
	)[0];
}

/** Lays out the transcript's row at index at y. */
export function layOutRow(tree: ReactTestRenderer, index: number, y: number) {
	const cell = transcriptList(tree)
		.findAll((node) => String(node.type) === "Item")
		[index]?.findAll((node) => String(node.type) === "View" && node.props.onLayout)[0];
	if (!cell) throw new Error(`no cell at row ${index}`);
	act(() => cell.props.onLayout({ nativeEvent: { layout: { x: 0, y, width: 390, height: 150 } } }));
}

/** Scrolls the transcript's list to y in its 4,000pt content. */
export function scrollTo(tree: ReactTestRenderer, y: number) {
	act(() =>
		transcriptList(tree).props.onScroll({
			nativeEvent: { contentOffset: { y }, contentSize: { height: 4_000 }, layoutMeasurement: { height: 600 } },
		}),
	);
}
