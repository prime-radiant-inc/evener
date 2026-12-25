// The harness permission dock: one choice at a time, and a refused choice can
// be tried again.
import type { ACPPermission } from "@evener/appwire-client";
import { act, type ReactTestRenderer } from "react-test-renderer";
import { expect, it, vi } from "vitest";
import { pressable, render } from "../renderNative.testkit";
import { ACPPermissionDock } from "./ACPPermissionDock";

vi.mock("react-native", async () => (await import("../renderNative.testkit")).nativeModuleMock());

const card: ACPPermission = {
	requestId: "req-1",
	title: "Save report",
	options: [
		{ optionId: "allow", name: "Permit", kind: "allow_once" },
		{ optionId: "reject", name: "Refuse", kind: "reject_once" },
	],
};

const disabled = (tree: ReactTestRenderer) =>
	card.options.map((option) => pressable(tree, option.name)?.props.accessibilityState?.disabled);
const alerts = (tree: ReactTestRenderer) =>
	tree.root.findAll((node) => typeof node.type === "string" && node.props.accessibilityRole === "alert");
const press = (tree: ReactTestRenderer) => act(async () => pressable(tree, "Permit")?.props.onPress());

it("holds every option while a choice is on its way, then offers them again with an alert if it fails", async () => {
	let refuse: (error: Error) => void = () => {};
	const decide = vi.fn<(optionId: string) => Promise<unknown>>(
		() => new Promise((_resolve, reject) => (refuse = reject)),
	);
	const tree = render(<ACPPermissionDock card={card} decide={decide} />);
	expect(disabled(tree)).toEqual([false, false]);

	await press(tree);
	expect(disabled(tree)).toEqual([true, true]);
	expect(alerts(tree)).toHaveLength(0);

	await act(async () => refuse(new Error("socket hung up")));
	expect(disabled(tree)).toEqual([false, false]);
	expect(alerts(tree)).toHaveLength(1);

	await press(tree);
	expect(decide.mock.calls).toEqual([["allow"], ["allow"]]);
	expect(alerts(tree)).toHaveLength(0);
});

it("offers no option while the phone is disconnected", () => {
	const tree = render(<ACPPermissionDock card={card} decide={null} />);
	expect(disabled(tree)).toEqual([true, true]);
});
