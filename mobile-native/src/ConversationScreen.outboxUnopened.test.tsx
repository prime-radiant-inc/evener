import { nativePlatform } from "./conversationPlatform.testkit";
import { mount, thread } from "./conversationScreenHarnessTestUtils";

// A Session opened while the phone cannot open its outbox at all, on the real
// ConversationScreen. The outbox is opened once for the whole app, so this case
// has a file of its own.

import type { ReactTestRenderer } from "react-test-renderer";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { advanceFakeTimers, press } from "./conversationScreenTestUtils";
import { renderedText, textOf } from "./renderNative.testkit";

const OUTBOX = "evener-mutations.db";
const LONGEST_PAUSE = 30_000;

beforeEach(() => {
	nativePlatform.sqlitePorts.set(OUTBOX, {
		execSync: () => {
			throw new Error("Error code 14: unable to open database file [driver-marker]");
		},
	});
	vi.useFakeTimers();
});

afterEach(() => {
	vi.useRealTimers();
});

function alerts(tree: ReactTestRenderer): string[] {
	return tree.root
		.findAll((node) => typeof node.type === "string" && node.props.accessibilityRole === "alert")
		.map((node) => textOf(node))
		.filter((text) => text !== "");
}

it("says a Stop was not kept until the outbox opens, then takes the next press", async () => {
	const { tree, hub } = await mount(thread("ref-outbox-unopened", "active"));
	await press(tree, "Stop");
	await advanceFakeTimers(100_000);
	expect(alerts(tree)).not.toEqual([]);
	expect(renderedText(tree)).not.toContain("driver-marker");
	expect(hub.mutations()).toEqual([]);

	nativePlatform.sqlitePorts.delete(OUTBOX);
	await advanceFakeTimers(LONGEST_PAUSE);
	expect(alerts(tree)).toEqual([]);

	await press(tree, "Stop");
	await advanceFakeTimers(0);
	expect(hub.mutations()).toEqual(["turn/interrupt"]);
	expect(alerts(tree)).toEqual([]);
});
