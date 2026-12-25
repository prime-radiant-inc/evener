import { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { OlderPagesHub, rows, shownRows } from "@evener/appwire-client/testing/olderPagesHub";
import { describe, expect, it } from "vitest";
import { createConversationService } from "../services/conversation";
import { createConversationStore, olderPageKey } from "./conversation";
import { ALL_TRUE_CAPS, makeThread } from "./conversationTestUtils";

const ref = "local:child";

async function openAgainst(count: number, pageBefore: boolean, prepare?: (hub: OlderPagesHub) => void) {
	const { pageBefore: _named, ...caps } = ALL_TRUE_CAPS;
	const hub = new OlderPagesHub({
		count,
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
	prepare?.(hub);
	const client = new FakeClient("ready");
	client.on("thread/read", hub.read);
	client.on("thread/turns/list", hub.list);
	const service = createConversationService(client);
	const store = createConversationStore();
	await store.getState().openProjected(service, ref);
	const shown = () => {
		const conversation = store.getState().conversation;
		if (conversation === null) throw new Error("the conversation must be open");
		return shownRows(conversation);
	};
	/** Scrolls up until nothing older is offered. */
	const toTheStart = async () => {
		for (let page = 0; olderPageKey(store.getState()) !== null; page += 1) {
			if (page > 50) throw new Error("older pages never end");
			const key = olderPageKey(store.getState());
			expect((await store.getState().loadOlder(service)).status).toBe("loaded");
			expect(olderPageKey(store.getState())).not.toBe(key);
		}
	};
	return { hub, service, store, shown, toTheStart, loadOlder: () => store.getState().loadOlder(service) };
}

describe("older pages after the hub restarted", () => {
	it.each([
		["from a position", true],
		["by cursor alone", false],
	])("goes on up in one scroll, paging %s", async (_how, pageBefore) => {
		const { hub, store, shown, loadOlder, toTheStart } = await openAgainst(60, pageBefore);
		await loadOlder();
		await loadOlder();
		expect(shown()).toEqual(rows(31, 60));

		hub.restart();
		const pages = hub.pages.length;
		expect((await loadOlder()).status).toBe("loaded");
		expect(store.getState().error).toBeNull();
		expect(store.getState().loadingOlder).toBe(false);
		expect(hub.reads).toBe(2);
		// The refused page and the one that replaced it.
		expect(hub.pages).toHaveLength(pages + 2);
		// Only a hub that pages from a position can skip what is held.
		if (pageBefore) expect(shown()).toEqual(rows(21, 60));

		await toTheStart();
		expect(shown()).toEqual(rows(1, 60));
		expect(store.getState().error).toBeNull();
	});

	it("keeps a cursor that is still good through a re-read", async () => {
		const { hub, service, store, loadOlder } = await openAgainst(60, true);
		await loadOlder();
		const cursor = store.getState().olderCursor;
		await store.getState().rehydrate(service);
		expect(store.getState().olderCursor).toBe(cursor);
		await loadOlder();
		expect(hub.served.at(-1)).toEqual(rows(31, 40));
	});

	it("reports the failure when the page is refused again", async () => {
		const { hub, store, loadOlder } = await openAgainst(60, true);
		hub.restart();
		hub.restartsAfterRead = true;
		expect((await loadOlder()).status).toBe("failed");
		expect(store.getState().loadingOlder).toBe(false);
	});
});
