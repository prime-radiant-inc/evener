import { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { OlderPagesHub, rows, shownRows } from "@evener/appwire-client/testing/olderPagesHub";
import { describe, expect, it } from "vitest";
import { createConversationService } from "../services/conversation";
import { createConversationStore, olderPageKey } from "./conversation";
import { ALL_TRUE_CAPS, makeThread } from "./conversationTestUtils";

const ref = "local:child";

/** Holds every read's answer, taken when it was asked for, until released. */
function holdReads(client: FakeClient, hub: OlderPagesHub) {
	const held: { asked: Promise<void>; markAsked: () => void; answer: Promise<void>; release: () => void }[] = [];
	const slot = (index: number) => {
		while (held.length <= index) {
			let markAsked = () => {};
			let release = () => {};
			const asked = new Promise<void>((resolve) => (markAsked = resolve));
			const answer = new Promise<void>((resolve) => (release = resolve));
			held.push({ asked, markAsked, answer, release });
		}
		return held[index] as (typeof held)[number];
	};
	let next = 0;
	client.on("thread/read", async (params) => {
		const read = slot(next);
		next += 1;
		const response = hub.read(params);
		read.markAsked();
		await read.answer;
		return response;
	});
	return slot;
}

async function openAgainst(count: number, pageBefore: boolean, window = 10, saved = false) {
	const { pageBefore: _named, ...caps } = ALL_TRUE_CAPS;
	const hub = new OlderPagesHub({
		count,
		window,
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
	hub.saved = saved;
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
	return { hub, client, service, store, shown, toTheStart, loadOlder: () => store.getState().loadOlder(service) };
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

	it("leaves a page alone whose re-read another read overtook", async () => {
		const { hub, client, service, store, shown, loadOlder } = await openAgainst(60, true);
		await loadOlder();
		hub.restart();
		const read = holdReads(client, hub);
		const page = loadOlder();
		await read(0).asked;
		const newer = store.getState().rehydrate(service);
		await read(1).asked;
		read(0).release();

		expect((await page).status).toBe("ignored");
		expect(store.getState().error).toBeNull();
		expect(store.getState().loadingOlder).toBe(false);

		read(1).release();
		await newer;
		expect((await loadOlder()).status).toBe("loaded");
		expect(shown()).toEqual(rows(31, 60));
	});

	it("leaves a page alone whose re-read was cut before a resync", async () => {
		const { hub, client, store, loadOlder } = await openAgainst(60, true);
		hub.restart();
		const read = holdReads(client, hub);
		const page = loadOlder();
		await read(0).asked;
		client.emitNotification({
			method: "evener/thread/resync",
			params: { threadId: "child", ref, bootGeneration: "1", epoch: 1 },
		});
		read(0).release();

		expect((await page).status).toBe("ignored");
		expect(store.getState().error).toBeNull();
		expect(store.getState().loadingOlder).toBe(false);
	});
});

describe("the error of an older page that failed", () => {
	async function failOnePage() {
		const opened = await openAgainst(60, true);
		opened.client.on("thread/turns/list", () => {
			throw new Error("unreachable");
		});
		expect((await opened.loadOlder()).status).toBe("failed");
		opened.client.on("thread/turns/list", opened.hub.list);
		const { error } = opened.store.getState();
		if (error === null) throw new Error("the failed page must leave an error");
		return { ...opened, error };
	}

	it("goes once a page loads", async () => {
		const { store, loadOlder } = await failOnePage();
		expect((await loadOlder()).status).toBe("loaded");
		expect(store.getState().error).toBeNull();
	});

	it("does not take another operation's error with it, even one that reads the same", async () => {
		const { store, loadOlder, error } = await failOnePage();
		store.getState().publishExternalError(error, ref, store.getState().conversationGeneration);
		expect((await loadOlder()).status).toBe("loaded");
		expect(store.getState().error).toBe(error);
	});
});

describe("older pages when a re-read leaves rows missing in between", () => {
	const hubs = [
		["from a position", true],
		["by cursor alone", false],
	] as const;

	it.each(hubs)(
		"offers the missing rows of a conversation held from its start, paging %s",
		async (_how, pageBefore) => {
			const { hub, service, store, shown, toTheStart } = await openAgainst(25, pageBefore);
			await toTheStart();
			expect(shown()).toEqual(rows(1, 25));

			hub.count = 60;
			await store.getState().rehydrate(service);
			expect(olderPageKey(store.getState())).not.toBeNull();
			const pages = hub.pages.length;
			await toTheStart();
			expect(shown()).toEqual(rows(1, 60));
			// The rows below the gap are held: nothing under it is asked for again.
			expect(hub.served.slice(pages)).toEqual([rows(41, 50), rows(31, 40), rows(21, 30)]);
		},
	);

	it.each(hubs)("takes up the held cursor again below the missing rows, paging %s", async (_how, pageBefore) => {
		const { hub, service, store, shown, toTheStart, loadOlder } = await openAgainst(60, pageBefore);
		await loadOlder();
		await loadOlder();
		hub.count = 85;
		await store.getState().rehydrate(service);
		const pages = hub.pages.length;
		await toTheStart();
		expect(shown()).toEqual(rows(1, 85));
		expect(hub.served.slice(pages)).toEqual([rows(66, 75), rows(56, 65), rows(21, 30), rows(11, 20), rows(1, 10)]);
	});

	it.each(hubs)("fills one gap after another, also past a restart, paging %s", async (_how, pageBefore) => {
		const { hub, service, store, shown, toTheStart, loadOlder } = await openAgainst(20, pageBefore);
		hub.count = 60;
		await store.getState().rehydrate(service);
		await loadOlder();
		hub.count = 100;
		await store.getState().rehydrate(service);
		await loadOlder();
		hub.restart();
		await toTheStart();
		expect(shown()).toEqual(rows(1, 100));
		expect(store.getState().error).toBeNull();
	});

	it("keeps the gap a re-read opens while a page from below it is on its way", async () => {
		const { hub, service, store, shown, toTheStart, loadOlder } = await openAgainst(60, true);
		const list = service.loadOlder;
		let release = () => {};
		service.loadOlder = async (cursor, before) => {
			const page = await list(cursor, before);
			await new Promise<void>((resolve) => {
				release = resolve;
			});
			return page;
		};
		const page = loadOlder();
		service.loadOlder = list;
		hub.count = 100;
		await store.getState().rehydrate(service);
		release();
		await page;
		await toTheStart();
		expect(shown()).toEqual(rows(1, 100));
	});

	it("pages through the gap when the cap trimmed rows below it", async () => {
		const { hub, service, store, shown, toTheStart } = await openAgainst(450, true, 100);
		await toTheStart();
		hub.count = 800;
		await store.getState().rehydrate(service);
		expect(store.getState().trimmedAbove).toBe(true);
		store.getState().setFollowingLiveEnd(false);
		await toTheStart();
		expect(shown()).toEqual(rows(1, 800));
	});

	it("pages a saved view through the gap", async () => {
		const { hub, service, store, shown, toTheStart } = await openAgainst(25, true);
		await toTheStart();
		hub.count = 60;
		hub.saved = true;
		await store.getState().rehydrate(service);
		expect(store.getState().savedView).not.toBeNull();
		await toTheStart();
		expect(shown()).toEqual(rows(1, 60));
	});

	it("fills a gap a saved view left open once the live view is back", async () => {
		const { hub, service, store, shown, toTheStart, loadOlder } = await openAgainst(60, true);
		await loadOlder();
		hub.count = 100;
		hub.saved = true;
		await store.getState().rehydrate(service);
		await loadOlder();
		hub.saved = false;
		await store.getState().rehydrate(service);
		expect(store.getState().savedView).toBeNull();
		await toTheStart();
		expect(shown()).toEqual(rows(1, 100));
		expect(store.getState().error).toBeNull();
	});
});

describe("older pages of a saved view on a hub that does not page from a position", () => {
	it("goes on to the start when the first older page comes from the saved index", async () => {
		const { hub, store, shown, toTheStart, loadOlder } = await openAgainst(60, false);
		hub.saved = true;
		await loadOlder();
		expect(store.getState().savedView).not.toBeNull();
		await toTheStart();
		expect(shown()).toEqual(rows(1, 60));
		expect(hub.pages).toHaveLength(5);
		expect((await loadOlder()).status).toBe("ignored");
		expect(hub.pages).toHaveLength(5);
	});

	it("goes on to the start when the conversation opens as a saved view", async () => {
		const { hub, store, shown, toTheStart } = await openAgainst(60, false, 10, true);
		expect(store.getState().savedView).not.toBeNull();
		await toTheStart();
		expect(shown()).toEqual(rows(1, 60));
		expect(hub.pages).toHaveLength(5);
	});

	it("offers nothing older for a saved view that holds the whole conversation", async () => {
		const { hub, store, loadOlder } = await openAgainst(5, false, 10, true);
		expect(olderPageKey(store.getState())).toBeNull();
		expect((await loadOlder()).status).toBe("ignored");
		expect(hub.pages).toHaveLength(0);
	});

	it("keeps its place when the saved view is read again", async () => {
		const { hub, service, store, shown, toTheStart, loadOlder } = await openAgainst(60, false, 10, true);
		await loadOlder();
		await loadOlder();
		await store.getState().rehydrate(service);
		await loadOlder();
		expect(hub.served.at(-1)).toEqual(rows(21, 30));
		await toTheStart();
		expect(shown()).toEqual(rows(1, 60));
	});

	it("goes on in the live view once the session runs again", async () => {
		const { hub, store, shown, toTheStart, loadOlder } = await openAgainst(60, false);
		hub.saved = true;
		await loadOlder();
		hub.saved = false;
		hub.restart();
		expect((await loadOlder()).status).toBe("loaded");
		expect(store.getState().savedView).toBeNull();
		await toTheStart();
		expect(shown()).toEqual(rows(1, 60));
		expect(store.getState().error).toBeNull();
	});
});
