import { WireError } from "@evener/appwire-client";
import { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { OlderPagesHub, rows, shownRows } from "@evener/appwire-client/testing/olderPagesHub";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { createConversationService } from "../conversation/services/conversation";
import { createConversationStore } from "../conversation/state/conversation";
import { ALL_TRUE_CAPS, makeThread } from "../conversation/state/conversationTestUtils";
import { attachHistory, createHistoryOwner, detachHistory, forgetHistoryForHub } from "./historyMemory";

const ref = "local:child";

beforeEach(() => {
	vi.useFakeTimers();
});
afterEach(() => {
	forgetHistoryForHub("hub");
	vi.useRealTimers();
});

function hubOf(pageBefore: boolean) {
	const { pageBefore: _named, ...caps } = ALL_TRUE_CAPS;
	return new OlderPagesHub({
		count: 100,
		window: 10,
		pageBefore,
		thread: (turns) =>
			makeThread({
				id: "child",
				sessionId: "child",
				turns,
				evener: {
					ref,
					instanceId: "child",
					capabilities: pageBefore ? { ...caps, pageBefore } : caps,
					queue: { revision: 1 },
					askPending: false,
				},
			}),
	});
}

describe("a pull that outlives its screen", () => {
	it.each([
		["the hub kept its cursors", true, false, 0],
		["the hub restarted", true, true, 0],
		["the hub restarted and pages by cursor alone", false, true, 0],
		["the hub restarted and the record grew", true, true, 7],
	])("ends with the page it asked for when %s", async (_how, pageBefore, restart, added) => {
		const hub = hubOf(pageBefore);
		let failing = false;
		const open = async () => {
			const client = new FakeClient("ready");
			client.on("thread/read", hub.read);
			client.on("thread/turns/list", (params) => {
				if (failing) throw new WireError("temporary", -32000, {});
				return hub.list(params);
			});
			const service = createConversationService(client);
			const store = createConversationStore();
			await store.getState().openProjected(service, ref);
			const shown = () => {
				const { conversation } = store.getState();
				if (!conversation) throw new Error("the conversation must be open");
				return shownRows(conversation);
			};
			return { service, store, shown };
		};

		const first = await open();
		const owner = createHistoryOwner("hub", ref, "child");
		const reader = Symbol("first");
		attachHistory(owner, first.store, first.service, reader);
		const leave = owner.paging.activate("reader");
		await owner.paging.request();
		await owner.paging.request();
		expect(first.shown()).toEqual(rows(71, 100));
		failing = true;
		await owner.paging.request().catch(() => {});
		expect(owner.paging.getSnapshot().pending).toBe(true);
		leave();
		detachHistory(owner, reader, first.store);

		failing = false;
		if (restart) hub.restart();
		hub.count += added;
		const second = await open();
		attachHistory(owner, second.store, second.service, Symbol("second"));
		owner.paging.activate("reader");
		await vi.advanceTimersByTimeAsync(300_000);

		expect(owner.paging.getSnapshot().pending).toBe(false);
		// Everything down to the row the pull stood at, and one page more.
		const shown = second.shown();
		expect(shown.at(-1)).toBe(100 + added);
		expect(shown[0]).toBeLessThan(71);
		expect(shown[0]).toBeGreaterThanOrEqual(61 - 10);
	});
});
