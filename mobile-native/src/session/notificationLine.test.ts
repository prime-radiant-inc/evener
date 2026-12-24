// What a notification line says when the frame's stated intent is blank: the
// reader must treat a whitespace-only description as absent (statedIntentOf's
// rule, the same one every other intent reader follows), so the subject falls
// to the next term in the chain instead of going blank. Built by hand rather
// than through the steering parser, which trims descriptions on the way in:
// the invariant is notificationLine's own contract, and must not depend on the
// parser's accident of construction.
import type { EvenerDelegateInfo, ParsedNotification } from "@evener/appwire-client";
import { describe, expect, it } from "vitest";
import { notificationLine } from "./notificationLine";

const delegate = (over: Partial<EvenerDelegateInfo> = {}): EvenerDelegateInfo => ({
	runGeneration: 1,
	delegateId: "d1",
	ownerSessionId: "s0",
	rootSessionId: "s0",
	childSessionId: "s1",
	transcriptRef: "local:child-1",
	type: "delegate",
	lifecycle: "running",
	phase: "running",
	status: "running",
	resumable: false,
	needsAttention: false,
	projectionRevision: 1,
	task: "Count the spare parts",
	originItemId: "item-1",
	runningForMs: 240_000,
	quietForMs: 1_000,
	...over,
});

describe("a message from another session", () => {
	const message = (over: Partial<ParsedNotification> = {}) =>
		notification({
			type: "session",
			delegateId: undefined,
			outcome: undefined,
			name: "Reader rows",
			message: "Touching it?",
			transcriptRef: "local:sender",
			...over,
		});

	it("names the sender, says the message, and opens the sender", () => {
		const line = notificationLine(message(), []);
		expect(line.kind).toBe("message");
		expect(line.headline).toContain("Reader rows");
		expect(line.detail).toBe("Touching it?");
		expect(line.session).toEqual({ ref: "local:sender", title: "Reader rows" });
	});

	it("from an unknown sender still says the message", () => {
		const line = notificationLine(message({ name: undefined, transcriptRef: undefined }), []);
		expect(line.detail).toBe("Touching it?");
		expect(line.session).toBeUndefined();
	});
});

const notification = (over: Partial<ParsedNotification> = {}): ParsedNotification => ({
	type: "delegate",
	title: "Delegate finished",
	tone: "neutral",
	secondary: "",
	excerpt: "",
	concerns: [],
	rawText: "Delegate finished",
	delegateId: "d1",
	outcome: "completed",
	...over,
});

describe("a delegate notification's subject", () => {
	// With no roster title to stand in, the description is the last term
	// before the neutral fallback, so a blank one must yield that fallback.
	// Asserted without pinning the fallback's copy: what must hold is that
	// the blank description never becomes the subject itself.
	it("reads a whitespace-only description as absent, so the subject never goes blank", () => {
		const line = notificationLine(notification({ description: "   " }), []);
		expect(line.headline.trim()).toBe(line.headline);
	});

	it("trims a stated description before it becomes the subject", () => {
		const line = notificationLine(notification({ description: "  Tidy the shelves  " }), []);
		expect(line.headline.startsWith("Tidy the shelves")).toBe(true);
	});

	it("prefers the roster's own title over the frame's stated description", () => {
		const line = notificationLine(notification({ description: "Tidy the shelves" }), [
			delegate({ description: undefined, task: "Count the spare parts" }),
		]);
		expect(line.headline).toContain("Count the spare parts");
	});
});
