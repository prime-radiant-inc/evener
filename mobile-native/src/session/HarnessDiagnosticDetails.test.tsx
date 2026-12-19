import { describe, expect, it, vi } from "vitest";
import type { HarnessDiagnostic } from "@evener/appwire-client";
import { act } from "react-test-renderer";
import { render, textOf } from "../renderNative.testkit";
import { HarnessDiagnosticDetails } from "./HarnessDiagnosticDetails";

vi.mock("react-native", async () => (await import("../renderNative.testkit")).nativeModuleMock());

const diagnostic = {
	class: "initialize_failed",
	headline: "HEADLINE-MARKER",
	nextStep: "NEXT-MARKER",
} as HarnessDiagnostic;

function texts(tree: ReturnType<typeof render>) {
	return tree.root.findAll((node) => String(node.type) === "Text").map(textOf);
}

describe("HarnessDiagnosticDetails", () => {
	it("keeps harness output behind its toggle", () => {
		const tree = render(<HarnessDiagnosticDetails diagnostic={diagnostic} text="STDERR-MARKER" testID="d" />);
		expect(texts(tree)).toContain("HEADLINE-MARKER");
		expect(texts(tree)).toContain("NEXT-MARKER");
		expect(tree.root.findAll((node) => node.props.testID === "d-text")).toHaveLength(0);
		const toggle = tree.root.findAll((node) => String(node.type) === "Pressable");
		expect(toggle).toHaveLength(1);
		act(() => toggle[0].props.onPress());
		const detail = tree.root.findAll((node) => node.props.testID === "d-text" && String(node.type) === "Text");
		expect(detail).toHaveLength(1);
		expect(textOf(detail[0])).toBe("STDERR-MARKER");
		expect(detail[0].props.selectable).toBe(true);
	});

	it("holds the opened report in a bounded scroll view", () => {
		const tree = render(<HarnessDiagnosticDetails diagnostic={diagnostic} text="STDERR-MARKER" testID="d" />);
		act(() => tree.root.findAll((node) => String(node.type) === "Pressable")[0].props.onPress());
		const scroller = tree.root.findAll(
			(node) => node.props.testID === "d-scroll" && String(node.type) === "ScrollView",
		);
		expect(scroller).toHaveLength(1);
		expect(scroller[0].props.style.maxHeight).toBeGreaterThan(0);
		expect(scroller[0].findAll((node) => node.props.testID === "d-text")).not.toHaveLength(0);
	});

	it("has no toggle when there is no detail", () => {
		const tree = render(<HarnessDiagnosticDetails diagnostic={diagnostic} text="" testID="d" />);
		expect(tree.root.findAll((node) => String(node.type) === "Pressable")).toHaveLength(0);
	});
});
