// The hub mints paging cursors under an identity of its own, so a hub restart
// retires every cursor a phone holds while the conversation's recorded history
// stays the same. These tests drive the real service, store and reader against
// a scripted hub that does exactly that.

import { type Thread, type ThreadItem, type ThreadItemPosition, type Turn, WireError } from "@evener/appwire-client";
import { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { createConversationService, READ_ITEM_LIMIT } from "../conversation/services/conversation";
import { createConversationStore, olderPageKey } from "../conversation/state/conversation";
import { ALL_TRUE_CAPS, makeThread } from "../conversation/state/conversationTestUtils";
import { attachHistory, createHistoryOwner, forgetHistoryForHub } from "./historyMemory";

beforeEach(() => forgetHistoryForHub("hub"));
afterEach(() => {
	forgetHistoryForHub("hub");
	vi.useRealTimers();
});

const REF = "local:thread";

function turnAt(entry: number): Turn {
	const item: ThreadItem = {
		type: "userMessage",
		id: `row-${entry}`,
		transcriptKey: `key-${entry}`,
		turnId: `turn-${entry}`,
		version: entry,
		position: { entry, item: 0 },
		text: `text ${entry}`,
	};
	return { id: `turn-${entry}`, itemsView: "fragment", status: "completed", version: entry, items: [item] };
}

/** A hub over one transcript of single-item entries 1..length. */
class PagingHub {
	readonly client = new FakeClient("ready");
	readonly pages: { cursor?: string; before?: ThreadItemPosition }[] = [];
	reads = 0;
	length: number;
	pagesBefore = true;
	/** Whether each refusal retires the cursors again, as a hub does that never settles. */
	refusesForever = false;
	/** Refusals still to come whatever cursor is sent. */
	refusals = 0;
	failReads = false;
	private incarnation = 1;

	constructor(length: number) {
		this.length = length;
		this.client.on("thread/read", () => {
			this.reads += 1;
			if (this.failReads) throw new Error("offline");
			const window = this.window(this.length + 1);
			return { ...this.facts(), thread: this.thread(window.turns), olderCursor: window.cursor };
		});
		this.client.on("thread/turns/list", (params) => {
			const { cursor, before } = params as { cursor?: string; before?: ThreadItemPosition };
			this.pages.push({ cursor, before });
			const [incarnation, boundary] = (cursor ?? `${this.incarnation}/`).split("/");
			const refused = this.refusesForever || this.refusals > 0 || Number(incarnation) !== this.incarnation;
			if (refused) {
				if (this.refusals > 0) this.refusals -= 1;
				if (this.refusesForever || Number(incarnation) === this.incarnation) this.restart();
				throw new WireError("refused", -32602, {
					evenerErrorInfo: "transcriptItemCursorStale",
					retryDisposition: "automatic",
				});
			}
			const window = this.window(before?.entry ?? Number(boundary));
			return { ...this.facts(), data: window.turns, nextCursor: window.cursor };
		});
	}

	restart(): void {
		this.incarnation += 1;
	}

	private facts() {
		return {
			bootGeneration: "1",
			epoch: 1,
			snapshot: { incarnation: "journal", length: this.length },
			servedFrom: "live-daemon",
			asOf: "2026-01-01T00:00:00Z",
		};
	}

	private window(before: number) {
		const first = Math.max(1, before - READ_ITEM_LIMIT);
		const turns = Array.from({ length: Math.max(0, before - first) }, (_, index) => turnAt(first + index));
		return { turns, cursor: first > 1 ? `${this.incarnation}/${first}` : undefined };
	}

	private thread(turns: Turn[]): Thread {
		return makeThread({
			turns,
			evener: {
				ref: REF,
				instanceId: "instance",
				queue: { revision: 0 },
				capabilities: { ...ALL_TRUE_CAPS, pageBefore: this.pagesBefore },
			},
		});
	}
}

async function reading(hub: PagingHub, pages: number) {
	const service = createConversationService(hub.client);
	const store = createConversationStore();
	await store.getState().openProjected(service, REF);
	store.getState().setFollowingLiveEnd(false);
	for (let page = 0; page < pages; page++) await store.getState().loadOlder(service);
	return { service, store };
}

type Store = Awaited<ReturnType<typeof reading>>["store"];
const shown = (store: Store) => (store.getState().conversation?.items ?? []).map((row) => row.position?.entry);
const range = (first: number, last: number) => Array.from({ length: last - first + 1 }, (_, index) => first + index);

it.each([true, false])(
	"reaches every older row after the hub retires its cursors (pages before %s)",
	async (before) => {
		const hub = new PagingHub(300);
		hub.pagesBefore = before;
		const { service, store } = await reading(hub, 3);
		expect(shown(store)).toEqual(range(141, 300));
		hub.restart();

		// One demand reads past the rows already shown.
		expect((await store.getState().loadOlder(service)).status).toBe("loaded");
		expect(shown(store)).toEqual(range(shown(store)[0] ?? 0, 300));
		expect(shown(store)[0]).toBeLessThan(141);
		expect(store.getState()).toMatchObject({ error: null, loadingOlder: false });

		for (let page = 0; page < 10 && olderPageKey(store.getState()) !== null; page++)
			await store.getState().loadOlder(service);
		expect(shown(store)).toEqual(range(1, 300));
	},
);

it("leaves no gap between the fresh window and the older rows it kept", async () => {
	const hub = new PagingHub(200);
	const { service, store } = await reading(hub, 1);
	expect(shown(store)).toEqual(range(121, 200));
	hub.length = 300;
	hub.restart();

	expect((await store.getState().loadOlder(service)).status).toBe("loaded");
	expect(shown(store)).toEqual(range(shown(store)[0] ?? 0, 300));
	expect(shown(store)[0]).toBeLessThan(121);
});

it("reaches the rows a trim dropped, and those missed meanwhile, after the hub retires its cursors", async () => {
	const hub = new PagingHub(900);
	const { service, store } = await reading(hub, 15);
	store.getState().setFollowingLiveEnd(true);
	expect(store.getState().trimmedAbove).toBe(true);
	store.getState().setFollowingLiveEnd(false);
	const oldest = shown(store)[0] ?? 0;
	hub.length = 1000;
	hub.restart();

	expect((await store.getState().loadOlder(service)).status).toBe("loaded");
	expect(shown(store)).toEqual(range(shown(store)[0] ?? 0, 1000));
	expect(shown(store)[0]).toBeLessThan(oldest);
});

it("keeps every row and stays bounded while the hub refuses each cursor", async () => {
	const hub = new PagingHub(300);
	const { service, store } = await reading(hub, 3);
	hub.refusesForever = true;
	const { reads } = hub;
	const pages = hub.pages.length;

	expect((await store.getState().loadOlder(service)).status).toBe("failed");
	expect(hub.pages.length - pages).toBe(2);
	expect(hub.reads - reads).toBe(2);
	expect(shown(store)).toEqual(range(141, 300));
	expect(store.getState().loadingOlder).toBe(false);

	// Each later attempt costs one page and one refresh.
	expect((await store.getState().loadOlder(service)).status).toBe("failed");
	expect(hub.pages.length - pages).toBe(3);

	hub.refusesForever = false;
	expect((await store.getState().loadOlder(service)).status).toBe("loaded");
	expect(shown(store)).toEqual(range(shown(store)[0] ?? 0, 300));
	expect(shown(store)[0]).toBeLessThan(141);
});

it.each([
	[
		"the hub refuses twice",
		(hub: PagingHub) => {
			hub.refusals = 2;
		},
	],
	[
		"the refresh fails",
		(hub: PagingHub) => {
			hub.restart();
			hub.failReads = true;
		},
	],
])("one reader demand settles on the next older page when %s", async (_case, disturb) => {
	const hub = new PagingHub(600);
	const { service, store } = await reading(hub, 2);
	const oldest = shown(store)[0] ?? 0;
	const owner = createHistoryOwner("hub", REF, "instance");
	attachHistory(owner, store, service, Symbol("reader"));
	disturb(hub);
	vi.useFakeTimers();
	const release = owner.paging.activate("reader");
	await owner.paging.request("reader").catch(() => {});
	expect(owner.paging.getSnapshot().pending).toBe(true);
	if (hub.failReads) {
		// The reconnect's own read replaces the cursor, outside any page request.
		hub.failReads = false;
		await store.getState().rehydrate(service);
	}
	await vi.advanceTimersByTimeAsync(5000);

	expect(owner.paging.getSnapshot()).toMatchObject({ pending: false, loading: false });
	expect(owner.requestedPage).toBeNull();
	expect(shown(store)).toEqual(range(shown(store)[0] ?? 0, 600));
	expect(shown(store)[0]).toBeLessThan(oldest);
	// The demand is for one page, not for the rest of the history.
	expect(shown(store)[0]).toBeGreaterThanOrEqual(oldest - READ_ITEM_LIMIT);
	release();
});
