import { nativePlatform } from "./conversationPlatform.testkit";
import { mount, thread, type } from "./conversationScreenHarnessTestUtils";

// What the Session says while the phone's storage refuses, on the real
// ConversationScreen over the real mutation runtime: never the database
// driver's own text, for as long as storage refuses and no longer.

import type { ReactTestRenderer } from "react-test-renderer";
import { act } from "react-test-renderer";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { actionErrors, advanceFakeTimers, ghostStates, press } from "./conversationScreenTestUtils";
import { nativeDrafts } from "./nativeDrafts";
import { getNativeMutationRuntime, nativeMutationTargetKey } from "./nativeMutationRuntime";
import { pressable, renderedText, settle, textOf } from "./renderNative.testkit";
import type { SqliteSync } from "./sqliteSync";

const DRIVER_TEXT = "Error code 13: database or disk is full [driver-marker]";
const READS = /^\s*(SELECT|PRAGMA|SAVEPOINT|RELEASE|ROLLBACK)/i;

/** The outbox database under the app, refusing what `refusing` names. */
const disk = { refusing: null as null | "writes" | "everything" };
let restore: () => void = () => {};

beforeEach(() => {
	getNativeMutationRuntime();
	const port = nativePlatform.sqlitePorts.get("evener-mutations.db") as SqliteSync;
	const real = { ...port };
	const check = (sql: string) => {
		if (disk.refusing === "everything" || (disk.refusing === "writes" && !READS.test(sql)))
			throw new Error(DRIVER_TEXT);
	};
	const guarded: SqliteSync = {
		execSync: (sql) => (check(sql), real.execSync(sql)),
		runSync: (sql, ...params) => (check(sql), real.runSync(sql, ...params)),
		getFirstSync: (sql, ...params) => (check(sql), real.getFirstSync(sql, ...params)),
		getAllSync: (sql, ...params) => (check(sql), real.getAllSync(sql, ...params)),
	};
	Object.assign(port, guarded);
	restore = () => Object.assign(port, real);
	vi.useFakeTimers();
});

afterEach(() => {
	disk.refusing = null;
	restore();
	vi.useRealTimers();
});

function alerts(tree: ReactTestRenderer): string[] {
	return tree.root
		.findAll((node) => typeof node.type === "string" && node.props.accessibilityRole === "alert")
		.map((node) => textOf(node));
}

function expectNotice(tree: ReactTestRenderer) {
	expect(alerts(tree).filter((text) => text !== "")).not.toEqual([]);
	expect(renderedText(tree)).not.toContain("driver-marker");
}

const LONGEST_PAUSE = 30_000;

it("says a refused Stop was not kept until storage works, then takes the next press", async () => {
	const { tree, hub } = await mount(thread("ref-stop-refused", "active"));
	disk.refusing = "writes";
	await press(tree, "Stop");
	expectNotice(tree);
	await advanceFakeTimers(100_000);
	expectNotice(tree);

	disk.refusing = null;
	await advanceFakeTimers(LONGEST_PAUSE);
	expect(alerts(tree)).toEqual([]);
	// The Stop is not repeated by itself, and nothing of the checks stays.
	expect(hub.mutations()).toEqual([]);
	const key = nativeMutationTargetKey("hub-1", "ref-stop-refused");
	expect((await getNativeMutationRuntime().read(key)).outbox).toEqual([]);
	expect(await getNativeMutationRuntime().storage.listRetainedConsumed()).toEqual([]);

	await press(tree, "Stop");
	await advanceFakeTimers(0);
	expect(hub.mutations()).toEqual(["turn/interrupt"]);
	expect(alerts(tree)).toEqual([]);
});

it("treats a typed /interrupt the phone could not keep the same way", async () => {
	const { tree, hub } = await mount(thread("ref-interrupt-refused", "active"));
	await type(tree, "/interrupt");
	disk.refusing = "writes";
	await act(async () => pressable(tree, "Interrupt")?.props.onPress());
	await settle();
	expect(actionErrors(tree)).toEqual(["not-sent"]);
	expectNotice(tree);

	disk.refusing = null;
	await advanceFakeTimers(LONGEST_PAUSE);
	expect(alerts(tree)).toEqual([]);
	expect(hub.mutations()).toEqual([]);
});

it("says a refused Discard was not kept until storage works, and keeps the message", async () => {
	const ref = "ref-discard-refused";
	const key = nativeMutationTargetKey("hub-1", ref);
	const { storage } = getNativeMutationRuntime();
	const record = await storage.enqueueIntent({
		targetRef: key,
		method: "turn/queue",
		payload: { ref, input: [{ type: "text", text: "kept" }] },
		attachments: [],
		optimisticDisplay: { method: "turn/queue" },
	});
	await storage.transferToRecovery(record.clientMutationId, "rejected", "refused");
	const { tree } = await mount(thread(ref, "idle"));
	expect(ghostStates(tree)).toEqual(["refused"]);
	disk.refusing = "writes";
	await press(tree, "Discard");
	expectNotice(tree);
	await advanceFakeTimers(100_000);
	expectNotice(tree);

	disk.refusing = null;
	await advanceFakeTimers(LONGEST_PAUSE);
	expect(alerts(tree)).toEqual([]);
	expect(ghostStates(tree)).toEqual(["refused"]);
	await press(tree, "Discard");
	expect(ghostStates(tree)).toEqual([]);
});

it("keeps the driver's text out of a failed read of the saved messages", async () => {
	disk.refusing = "everything";
	const { tree } = await mount(thread("ref-read-refused", "idle"));
	// The read fence logs its own failure.
	vi.mocked(console.error).mockClear();
	expectNotice(tree);
	disk.refusing = null;
	await advanceFakeTimers(LONGEST_PAUSE);
	expect(alerts(tree)).toEqual([]);
});

it("finishes a refused cleanup of recovered messages, and its notice goes, once storage works", async () => {
	const ref = "ref-cleanup-refused";
	const destination = { hubId: "hub-1", sessionRef: ref };
	nativeDrafts().write(destination, { draft: "", unconfirmed: null, completedCommandRecoveryIds: ["settled"] });
	disk.refusing = "writes";
	const { tree, hub } = await mount(thread(ref, "idle"));
	expectNotice(tree);
	await advanceFakeTimers(100_000);
	expectNotice(tree);

	disk.refusing = null;
	await advanceFakeTimers(LONGEST_PAUSE);
	expect(alerts(tree)).toEqual([]);
	expect(nativeDrafts().read(destination).completedCommandRecoveryIds ?? []).toEqual([]);
	expect(hub.mutations()).toEqual([]);
});
