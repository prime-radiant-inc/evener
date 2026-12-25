// ConversationStore (Zustand) tests with a fake ConversationService.
// Covers generation safety, notification routing, draft preservation,
// conflict restore, and no auto-retry.

import type { AnyNotification } from "@evener/appwire-client";
import { WireError } from "@evener/appwire-client";
import { deferred } from "@evener/appwire-client/testing/deferred";
import { describe, expect, it, vi } from "vitest";
import type { MobileConversation } from "../../projectedRows";
import type { ConversationReadProjection } from "../services/conversation";
import { createConversationStore, olderPageKey } from "./conversation";
import {
	ALL_TRUE_CAPS,
	FakeConversationService,
	historyUpdated,
	makeControlledRead,
	makeConversation,
	makeReadProjectionResult,
	makeThread,
	openedStore,
	readServing,
	statusChanged,
	textInput,
	yieldMicrotask,
} from "./conversationTestUtils";

describe("ConversationStore", () => {
	describe("openProjected", () => {
		// The initial read is the same thread/read (subscribe + replaceSubscription)
		// as a reread: a frame delivered before its response is already folded
		// into the snapshot, so it is neither replayed nor a reason to reread.
		it("does not reread for a frame that precedes the initial read's response", async () => {
			const service = new FakeConversationService();
			service.readProjectionResult = makeReadProjectionResult(makeThread({ status: { type: "idle" } }));
			const store = createConversationStore();
			const ctrl = makeControlledRead(service);
			const opening = store.getState().openProjected(service, "ref-1");
			await ctrl.started(1);
			service.notificationHandler?.(statusChanged({ type: "active" }));
			await ctrl.ready(1);
			ctrl.release();
			await ctrl.completed(1);
			await opening;
			await yieldMicrotask();
			expect(service.readProjectionCalls).toHaveLength(1);
			expect(store.getState().conversation?.status).toEqual({ type: "idle" });
		});

		it("uses readProjection to set conversation and cursor", async () => {
			const service = new FakeConversationService();
			const store = createConversationStore();
			service.readProjectionResult = readServing(makeConversation({ threadId: "thread-proj" }), "cursor-initial");
			await store.getState().openProjected(service, "ref-1");
			expect(store.getState().conversation?.threadId).toBe("thread-proj");
			expect(store.getState().olderCursor).toBe("cursor-initial");
			expect(store.getState().status).toBe("open");
		});

		it("subscribes to notifications", async () => {
			const service = new FakeConversationService();
			const store = createConversationStore();
			await store.getState().openProjected(service, "ref-1");
			// The store should have subscribed for notifications
			expect(service.notificationHandler).not.toBeNull();
		});

		it("preserves olderCursor across openProjected", async () => {
			const service = new FakeConversationService();
			const store = createConversationStore();
			service.readProjectionResult = readServing(makeConversation(), "page-1");
			await store.getState().openProjected(service, "ref-1");
			expect(store.getState().olderCursor).toBe("page-1");
		});

		it("resets draft from prior thread (I8)", async () => {
			const service = new FakeConversationService();
			const store = createConversationStore();
			// Set draft from a prior thread
			store.getState().setDraft("old thread draft");
			// Open a new projected conversation
			service.readProjectionResult = readServing(makeConversation(), null);
			await store.getState().openProjected(service, "ref-1");
			// Draft should be reset — not carried from the prior thread.
			expect(store.getState().draft).toBe("");
		});

		it("suspends without clearing the displayed conversation and blocks mutations", async () => {
			const service = new FakeConversationService();
			const store = createConversationStore();
			await store.getState().openProjected(service, "ref-1");
			const before = store.getState().conversation;
			const oldHandler = service.notificationHandler;

			store.getState().suspendProjected();
			expect(store.getState().conversation).toBe(before);
			expect(store.getState().status).toBe("opening");
			await store.getState().send(service, textInput("blocked"));
			expect(service.sendCallCount).toBe(0);

			oldHandler?.({
				method: "thread/status/changed",
				params: {
					threadId: "thread-1",
					ref: "ref-1",
					status: { type: "running" },
				},
			} as AnyNotification);
			expect(store.getState().conversation).toBe(before);
		});

		it("retains the display while resuming and installs a fresh subscribed read", async () => {
			const service = new FakeConversationService();
			const store = createConversationStore();
			await store.getState().openProjected(service, "ref-1");
			const before = store.getState().conversation;
			store.getState().suspendProjected();
			let release!: (value: ConversationReadProjection) => void;
			service.readProjectionBlock = new Promise((resolve) => {
				release = resolve;
			});

			const resume = store.getState().resumeProjected(service, "ref-1");
			expect(store.getState().conversation).toBe(before);
			expect(store.getState().status).toBe("opening");
			expect(service.readProjectionCalls).toHaveLength(2);
			await store.getState().send(service, textInput("blocked while resuming"));
			expect(service.sendCallCount).toBe(0);
			release({
				// The real service's hydrateThread stamps ThreadModel.olderCursor
				// from the same response field this wrapper's own olderCursor
				// carries (threadFields, reducer.ts) — a real resumed read could
				// never hand back a conversation whose own cursor field disagrees
				// with the wrapper's.
				conversation: { ...(before as MobileConversation), olderCursor: "cursor-resumed" },
				olderCursor: "cursor-resumed",
			});
			await resume;
			expect(store.getState().status).toBe("open");
			expect(store.getState().conversation?.threadId).toBe(before?.threadId);
			expect(store.getState().olderCursor).toBe("cursor-resumed");
			expect(service.notificationHandler).not.toBeNull();
		});

		// Retention is keyed by the session, not the service object: a rebuilt
		// client resumes the same ref and keeps the display. A read that names a
		// different thread still replaces it, on the read's own identity.
		it("replaces the retained display when the resume's read names another thread", async () => {
			const service = new FakeConversationService();
			service.openConv = makeConversation({
				threadId: "thread-1",
				instanceId: "instance-1",
				items: [{ kind: "user", id: "held", text: "held" }],
			});
			const otherService = new FakeConversationService();
			otherService.openConv = makeConversation({
				threadId: "thread-2",
				instanceId: "instance-2",
				items: [{ kind: "user", id: "replacement", text: "replacement" }],
			});
			const store = createConversationStore();
			await store.getState().openProjected(service, "ref-1");
			expect(store.getState().conversation?.items.map((item) => item.id)).toEqual(["held"]);
			store.getState().suspendProjected();
			await store.getState().resumeProjected(otherService, "ref-1");
			expect(store.getState().conversation?.threadId).toBe("thread-2");
			// The held row is gone: the read's instance identity replaced the
			// history rather than merging into it.
			expect(store.getState().conversation?.items.map((item) => item.id)).toEqual(["replacement"]);
			expect(store.getState().status).toBe("open");
		});

		function projectionFor(service: FakeConversationService): ConversationReadProjection {
			return {
				conversation: service.openConv,
				olderCursor: null,
			};
		}

		// A session suspended mid-life, resumed by a fresh service object (the
		// connection client a reconnect or foreground rebuilds) whose read is held
		// open, so a test can land frames or assert the retained rows first.
		async function beginRebuiltClientResume(versioned: boolean) {
			const service = new FakeConversationService();
			service.openConv = makeConversation({ items: [{ kind: "user", id: "u1", text: "first" }] }, versioned);
			const store = createConversationStore();
			await store.getState().openProjected(service, "ref-1");
			store.getState().suspendProjected();
			const rebuilt = new FakeConversationService();
			rebuilt.openConv = service.openConv;
			const read = deferred<ConversationReadProjection>();
			rebuilt.readProjectionBlock = read.promise;
			const resume = store.getState().resumeProjected(rebuilt, "ref-1");
			await yieldMicrotask();
			return { store, rebuilt, read, resume };
		}

		// A rebuilt client (a reconnect, or the app returning to the front)
		// resumes the same session through a new service object. The transcript
		// stays on screen and the fresh read merges into it.
		it("retains the transcript while a rebuilt client's read lands", async () => {
			const { store, rebuilt, read, resume } = await beginRebuiltClientResume(false);
			const ids = () => store.getState().conversation?.items.map((item) => item.id);
			expect(ids()).toEqual(["u1"]);
			expect(store.getState().status).toBe("opening");

			read.resolve(projectionFor(rebuilt));
			await resume;
			expect(store.getState().status).toBe("open");
			expect(ids()).toEqual(["u1"]);
		});

		// The subscription is already installed and nothing else will deliver a
		// frame that races the read, so the store must fold it in itself.
		it("keeps a frame that lands while a rebuilt client's read is in flight", async () => {
			const { store, rebuilt, read, resume } = await beginRebuiltClientResume(true);
			const ids = () => store.getState().conversation?.items.map((item) => item.id);
			rebuilt.notificationHandler?.({
				method: "history/updated",
				params: {
					threadId: "thread-1",
					ref: "ref-1",
					bootGeneration: "1",
					epoch: 1,
					snapshot: { incarnation: "inc-1", length: 1 },
					turns: [{ id: "t2", status: "completed" }],
					items: [{ type: "userMessage", id: "u2", text: "second", turnId: "t2" }],
				},
			} as AnyNotification);
			expect(ids()).toContain("u2");

			read.resolve(projectionFor(rebuilt));
			await resume;
			expect(ids()).toContain("u2");
		});

		// A resync that invalidates the retained history while the read is in
		// flight asks for one authoritative reread. The request cannot be served
		// while the resume is still opening, so it must be remembered and drained
		// when the resume settles — otherwise the store opens on invalidated
		// history with nothing scheduled to repair it.
		it("repairs history when a resync lands while the rebuilt client's read is in flight", async () => {
			const { rebuilt, read, resume } = await beginRebuiltClientResume(true);
			rebuilt.notificationHandler?.({
				method: "evener/thread/resync",
				params: { threadId: "thread-1", ref: "ref-1", bootGeneration: "1", epoch: 2 },
			} as AnyNotification);

			const readsBefore = rebuilt.readProjectionCalls.length;
			rebuilt.readProjectionBlock = null;
			read.resolve(projectionFor(rebuilt));
			await resume;
			await yieldMicrotask();
			expect(rebuilt.readProjectionCalls.length).toBeGreaterThan(readsBefore);
		});

		it("retains the suspended display when the fresh subscribed read fails", async () => {
			const service = new FakeConversationService();
			const store = createConversationStore();
			await store.getState().openProjected(service, "ref-1");
			const before = store.getState().conversation;
			store.getState().suspendProjected();
			service.readProjectionBlock = Promise.reject(new Error("resume failed"));

			await store.getState().resumeProjected(service, "ref-1");
			expect(store.getState().conversation).toBe(before);
			expect(store.getState().status).toBe("error");
			expect(store.getState().error).toBe("resume failed");
			await store.getState().send(service, textInput("blocked"));
			expect(service.sendCallCount).toBe(0);
		});

		it("preserves completed older-page history across a resumed latest read", async () => {
			const service = new FakeConversationService();
			const store = createConversationStore();
			const latest = makeConversation({
				threadId: "thread-1",
				instanceId: "instance-1",
				items: [{ kind: "user", id: "new", text: "new", position: { entry: 2, item: 0 } }],
			});
			service.readProjectionResult = readServing(latest, "cursor-1");
			service.olderItems = {
				items: [{ kind: "user", id: "old", text: "old", position: { entry: 1, item: 0 } }],
				nextCursor: "cursor-2",
			};
			await store.getState().openProjected(service, "ref-1");
			await store.getState().loadOlder(service);
			expect(store.getState().conversation?.items.map((item) => item.id)).toEqual(["old", "new"]);
			store.getState().suspendProjected();
			let release!: (value: ConversationReadProjection) => void;
			service.readProjectionBlock = new Promise((resolve) => {
				release = resolve;
			});
			const resume = store.getState().resumeProjected(service, "ref-1");
			expect(store.getState().conversation?.items.map((item) => item.id)).toEqual(["old", "new"]);
			release({
				conversation: latest,
				olderCursor: null,
			});
			await resume;
			expect(store.getState().conversation?.items.map((item) => item.id)).toEqual(["old", "new"]);
			expect(store.getState().olderCursor).toBe("cursor-2");

			await store.getState().rehydrate(service);
			expect(store.getState().conversation?.items.map((item) => item.id)).toEqual(["old", "new"]);
			expect(store.getState().olderCursor).toBe("cursor-2");

			const replacement = makeConversation({
				threadId: "thread-1",
				instanceId: "instance-2",
				items: [{ kind: "user", id: "replacement", text: "replacement" }],
			});
			service.readProjectionBlock = null;
			service.readProjectionResult = readServing(replacement, "fresh-cursor");
			await store.getState().rehydrate(service);
			expect(store.getState().conversation?.items.map((item) => item.id)).toEqual(["replacement"]);
			expect(store.getState().olderCursor).toBe("fresh-cursor");
		});

		it("invalidates an open that is still awaiting its first projection", async () => {
			const service = new FakeConversationService();
			const store = createConversationStore();
			let release!: (value: ConversationReadProjection) => void;
			service.readProjectionBlock = new Promise((resolve) => {
				release = resolve;
			});
			const opening = store.getState().openProjected(service, "ref-1");
			store.getState().suspendProjected();
			release({
				conversation: makeConversation(),
				olderCursor: null,
			});
			await opening;
			expect(store.getState().conversation).toBeNull();
			expect(store.getState().status).toBe("opening");
		});
	});

	describe("loadOlder retained cap and ordering", () => {
		// A long live session trims its oldest rows at the cap. Scrolling up
		// must still bring older history into view.
		it("shows an older page past the cap while you read above the live end", async () => {
			const service = new FakeConversationService();
			service.openConv = makeConversation({
				items: Array.from({ length: 600 }, (_, i) => ({ kind: "user" as const, id: `live-${i}`, text: `live ${i}` })),
			});
			const store = createConversationStore();
			await store.getState().open(service, "ref-1");
			store.setState({ olderCursor: "cursor-1" });
			store.getState().setFollowingLiveEnd(false);
			service.olderItems = {
				items: Array.from({ length: 20 }, (_, i) => ({ kind: "user" as const, id: `older-${i}`, text: `older ${i}` })),
				nextCursor: "cursor-2",
				hasEarlierItems: true,
			};
			await store.getState().loadOlder(service);
			const ids = store.getState().conversation?.items.map((row) => row.id) ?? [];
			expect(ids[0]).toBe("older-0");
			expect(ids.at(-1)).toBe("live-599");
			expect(store.getState().olderCursor).toBe("cursor-2");
		});

		// Positioned rows, as a hub serves them: row i sits at entry i.
		const positionedRow = (i: number) => ({
			kind: "user" as const,
			id: `row-${i}`,
			text: `row ${i}`,
			position: { entry: i, item: 0 },
		});
		const positionedRows = (from: number, to: number) =>
			Array.from({ length: to - from }, (_, i) => positionedRow(from + i));

		it("pages the rows the cap trimmed back, in order, once you scroll up", async () => {
			const service = new FakeConversationService();
			// Watched from its start, so the first read held it all: no cursor.
			service.openConv = makeConversation({ items: positionedRows(0, 600) });
			const store = createConversationStore();
			await store.getState().open(service, "ref-1");
			expect(store.getState().conversation?.items[0]?.id).toBe("row-100");
			expect(store.getState().trimmedAbove).toBe(true);
			expect(store.getState().olderCursor).toBeNull();

			store.getState().setFollowingLiveEnd(false);
			service.olderItems = { items: positionedRows(0, 100), nextCursor: undefined, hasEarlierItems: false };
			expect((await store.getState().loadOlder(service)).status).toBe("loaded");
			// The page names the oldest row kept, with no cursor to rebase.
			expect(service.olderRequests).toEqual([{ cursor: null, before: { entry: 100, item: 0 } }]);
			expect(store.getState().conversation?.items.map((row) => row.id)).toEqual(
				positionedRows(0, 600).map((row) => row.id),
			);
			expect(store.getState().trimmedAbove).toBe(false);
		});

		it("rebases the cursor it holds onto the oldest row kept", async () => {
			const { service, store } = await openedStore(makeConversation({ items: positionedRows(100, 700) }));
			store.setState({ olderCursor: "cursor-1" });
			store.getState().setFollowingLiveEnd(false);
			service.olderItems = { items: positionedRows(100, 200), nextCursor: "cursor-1" };
			await store.getState().loadOlder(service);
			expect(service.olderRequests).toEqual([{ cursor: "cursor-1", before: { entry: 200, item: 0 } }]);
		});

		it("keeps rows from every loaded page through a refresh and a reconnect", async () => {
			const service = new FakeConversationService();
			service.openConv = makeConversation({ items: positionedRows(200, 300) });
			service.olderCursor = "cursor-2";
			const store = createConversationStore();
			await store.getState().openProjected(service, "ref-1");
			store.getState().setFollowingLiveEnd(false);
			service.olderItems = { items: positionedRows(100, 200), nextCursor: "cursor-1" };
			expect((await store.getState().loadOlder(service)).status).toBe("loaded");
			service.olderItems = { items: positionedRows(0, 100), nextCursor: undefined, hasEarlierItems: false };
			expect((await store.getState().loadOlder(service)).status).toBe("loaded");
			const expected = positionedRows(0, 300).map((row) => row.id);
			expect(store.getState().conversation?.items.map((row) => row.id)).toEqual(expected);

			await store.getState().rehydrate(service);
			expect(store.getState().conversation?.items.map((row) => row.id)).toEqual(expected);

			await store.getState().resumeProjected(service, "ref-1");
			expect(store.getState().conversation?.items.map((row) => row.id)).toEqual(expected);
		});

		it("keeps the pages you load while reading above, and trims them when you return to the live end", async () => {
			const { service, store } = await openedStore(makeConversation({ items: positionedRows(100, 550) }));
			store.setState({ olderCursor: "cursor-1" });
			store.getState().setFollowingLiveEnd(false);
			service.olderItems = { items: positionedRows(0, 100), nextCursor: undefined };
			await store.getState().loadOlder(service);
			// 550 rows, past the cap: none trimmed while you read above them.
			expect(store.getState().conversation?.items).toHaveLength(550);
			expect(store.getState().conversation?.items[0]?.id).toBe("row-0");
			expect(store.getState().trimmedAbove).toBe(false);

			store.getState().setFollowingLiveEnd(true);
			expect(store.getState().conversation?.items).toHaveLength(500);
			expect(store.getState().conversation?.items[0]?.id).toBe("row-50");
			expect(store.getState().trimmedAbove).toBe(true);
		});

		// Trimmed rows could never come back from a hub that doesn't page
		// from a before position (an older hub, or a thread on another host
		// until #3176), so its threads keep every row.
		it("never trims a thread whose read doesn't say pageBefore", async () => {
			const service = new FakeConversationService();
			service.openConv = makeConversation({
				items: positionedRows(0, 600),
				capabilities: { ...ALL_TRUE_CAPS, pageBefore: false },
			});
			const store = createConversationStore();
			await store.getState().open(service, "host:thread-1");
			expect(store.getState().conversation?.items).toHaveLength(600);
			expect(store.getState().trimmedAbove).toBe(false);
		});

		// A status frame that names no pageBefore (one straight from a daemon;
		// the hub stamps the frames it relays) leaves the last answer, so
		// trimming stays on.
		it("keeps trimming after a status frame that doesn't name pageBefore", async () => {
			const service = new FakeConversationService();
			service.openConv = makeConversation({ items: positionedRows(0, 600) });
			const store = createConversationStore();
			await store.getState().openProjected(service, "ref-1");
			const { pageBefore: _dropped, ...daemonCaps } = ALL_TRUE_CAPS;
			store.getState().applyNotification({
				method: "thread/status/changed",
				params: { threadId: "thread-1", ref: "ref-1", status: { type: "idle" }, capabilities: daemonCaps },
			} as unknown as AnyNotification);
			// Read above, page the trimmed rows back, and return: the window
			// trims again.
			store.getState().setFollowingLiveEnd(false);
			service.olderItems = { items: positionedRows(0, 100), nextCursor: undefined, hasEarlierItems: false };
			expect((await store.getState().loadOlder(service)).status).toBe("loaded");
			expect(store.getState().conversation?.items).toHaveLength(600);
			store.getState().setFollowingLiveEnd(true);
			expect(store.getState().conversation?.items).toHaveLength(500);
			expect(store.getState().conversation?.items[0]?.id).toBe("row-100");
		});

		// A read of the same instance from a hub that no longer pages from a
		// before position (a hub downgraded under a running daemon) can't bring
		// the trimmed rows back, so the store asks it for nothing above them.
		it("asks for no page above a trim once a read stops saying pageBefore", async () => {
			const service = new FakeConversationService();
			service.openConv = makeConversation({ items: positionedRows(0, 600) });
			const store = createConversationStore();
			await store.getState().openProjected(service, "ref-1");
			expect(store.getState().trimmedAbove).toBe(true);
			service.openConv = makeConversation({
				items: positionedRows(0, 600),
				capabilities: { ...ALL_TRUE_CAPS, pageBefore: false },
			});
			await store.getState().rehydrate(service);
			store.getState().setFollowingLiveEnd(false);
			service.olderItems = { items: positionedRows(0, 100), nextCursor: undefined, hasEarlierItems: false };
			expect((await store.getState().loadOlder(service)).status).toBe("ignored");
			expect(service.olderRequests).toEqual([]);
		});

		// A page attempt's key tells every cursor and trim boundary apart, whatever
		// characters the hub's opaque cursor holds.
		it("keys a page attempt so no cursor can pass for a cursor and a boundary", () => {
			const conversation = makeConversation({ items: positionedRows(1, 3) });
			const cursorOnly = olderPageKey({ olderCursor: "abc@1.0", trimmedAbove: false, conversation });
			const cursorAndBoundary = olderPageKey({ olderCursor: "abc", trimmedAbove: true, conversation });
			expect(cursorOnly).not.toBe(cursorAndBoundary);
		});

		// The hub stamps pageBefore on the status frames it relays, so a value
		// there is the hub's answer as much as a read's.
		const statusFrame = (pageBefore: unknown, threadId = "thread-1") =>
			({
				method: "thread/status/changed",
				params: { threadId, ref: "ref-1", status: { type: "idle" }, capabilities: { ...ALL_TRUE_CAPS, pageBefore } },
			}) as unknown as AnyNotification;
		const openRows = async (service: FakeConversationService, pageBefore: boolean) => {
			service.openConv = makeConversation({
				items: positionedRows(0, 600),
				capabilities: { ...ALL_TRUE_CAPS, pageBefore },
			});
			const store = createConversationStore();
			await store.getState().openProjected(service, "ref-1");
			return store;
		};
		const returnToEnd = (store: ReturnType<typeof createConversationStore>) => {
			store.getState().setFollowingLiveEnd(false);
			store.getState().setFollowingLiveEnd(true);
		};

		it("starts trimming when a status frame says the hub pages before", async () => {
			const store = await openRows(new FakeConversationService(), false);
			expect(store.getState().conversation?.items).toHaveLength(600);
			store.getState().applyNotification(statusFrame(true));
			returnToEnd(store);
			expect(store.getState().conversation?.items).toHaveLength(500);
		});

		// A hub that stops paging before (a downgrade, rare) stops future trims
		// at once. Rows already trimmed stay trimmed for this open, and nothing
		// is asked for above them; reopening the session reads them back.
		it("stops trimming at once when a status frame says the hub doesn't page before", async () => {
			const service = new FakeConversationService();
			service.openConv = makeConversation({ items: positionedRows(100, 550) });
			const store = createConversationStore();
			await store.getState().openProjected(service, "ref-1");
			store.setState({ olderCursor: "cursor-1" });
			store.getState().setFollowingLiveEnd(false);
			service.olderItems = { items: positionedRows(0, 100), nextCursor: undefined };
			await store.getState().loadOlder(service);
			expect(store.getState().conversation?.items).toHaveLength(550);
			store.getState().applyNotification(statusFrame(false));
			store.getState().setFollowingLiveEnd(true);
			expect(store.getState().conversation?.items).toHaveLength(550);
			expect(store.getState().trimmedAbove).toBe(false);
		});

		it("keeps rows already trimmed when the hub stops paging before, until a reopen reads them back", async () => {
			const service = new FakeConversationService();
			const store = await openRows(service, true);
			expect(store.getState().conversation?.items).toHaveLength(500);
			store.getState().applyNotification(statusFrame(false));
			expect(store.getState().trimmedAbove).toBe(true);
			expect(store.getState().conversation?.items).toHaveLength(500);
			store.getState().setFollowingLiveEnd(false);
			service.olderItems = { items: positionedRows(0, 100), nextCursor: undefined, hasEarlierItems: false };
			expect((await store.getState().loadOlder(service)).status).toBe("ignored");
			expect(service.olderRequests).toEqual([]);
			service.openConv = makeConversation({
				items: positionedRows(0, 600),
				capabilities: { ...ALL_TRUE_CAPS, pageBefore: false },
			});
			await store.getState().openProjected(service, "ref-1");
			expect(store.getState().conversation?.items).toHaveLength(600);
			expect(store.getState().trimmedAbove).toBe(false);
		});

		// A capability belongs to a thread: a frame for another thread under
		// this ref (a reset, say) says nothing about this one.
		it("ignores another thread's pageBefore true", async () => {
			const store = await openRows(new FakeConversationService(), false);
			store.getState().applyNotification(statusFrame(true, "thread-other"));
			returnToEnd(store);
			expect(store.getState().conversation?.items).toHaveLength(600);
		});

		it("ignores another thread's pageBefore false", async () => {
			const service = new FakeConversationService();
			const store = await openRows(service, true);
			store.getState().applyNotification(statusFrame(false, "thread-other"));
			store.getState().setFollowingLiveEnd(false);
			service.olderItems = { items: positionedRows(0, 100), nextCursor: undefined, hasEarlierItems: false };
			expect((await store.getState().loadOlder(service)).status).toBe("loaded");
		});

		it.each([
			["a string", "yes"],
			["null", null],
		] as const)("keeps trimming past a pageBefore that is %s", async (_kind, said) => {
			const store = await openRows(new FakeConversationService(), true);
			store.getState().applyNotification(statusFrame(said));
			returnToEnd(store);
			expect(store.getState().conversation?.items).toHaveLength(500);
			expect(store.getState().trimmedAbove).toBe(true);
		});

		it("never starts trimming on a pageBefore that isn't a boolean", async () => {
			const store = await openRows(new FakeConversationService(), false);
			store.getState().applyNotification(statusFrame("yes"));
			returnToEnd(store);
			expect(store.getState().conversation?.items).toHaveLength(600);
		});

		// Back at the end while an older page is in flight: the trim drops the
		// rows the page was asked from above, so the page is dropped too, or
		// merged it would leave those rows a hole nothing pages back.
		it("drops a page in flight when the return to the end trims", async () => {
			const { service, store } = await openedStore(makeConversation({ items: positionedRows(100, 700) }));
			store.setState({ olderCursor: "cursor-1" });
			store.getState().setFollowingLiveEnd(false);
			service.olderItems = { items: positionedRows(0, 100), nextCursor: "cursor-2", hasEarlierItems: true };
			await store.getState().loadOlder(service);
			expect(store.getState().conversation?.items[0]?.id).toBe("row-0");

			let deliver!: (page: unknown) => void;
			service.olderItems = new Promise((resolve) => {
				deliver = resolve;
			}) as never;
			const inFlight = store.getState().loadOlder(service);
			store.getState().setFollowingLiveEnd(true);
			expect(store.getState().loadingOlder).toBe(false);
			expect(store.getState().trimmedAbove).toBe(true);
			deliver({ turnsPage: { data: [], nextCursor: "cursor-3" }, nextCursor: "cursor-3" });
			expect(await inFlight).toEqual({ status: "ignored" });
			expect(store.getState().olderCursor).toBe("cursor-2");
			expect(store.getState().conversation?.items[0]?.id).toBe("row-200");
		});

		// A read of another instance replaces the window, and the rows it
		// trimmed with it.
		it("forgets a trim when a read replaces the instance", async () => {
			const service = new FakeConversationService();
			service.openConv = makeConversation({ items: positionedRows(0, 600) });
			const store = createConversationStore();
			await store.getState().openProjected(service, "ref-1");
			expect(store.getState().trimmedAbove).toBe(true);
			service.openConv = makeConversation({ items: positionedRows(0, 10), instanceId: "instance-2" });
			await store.getState().rehydrate(service);
			expect(store.getState().conversation?.items).toHaveLength(10);
			expect(store.getState().trimmedAbove).toBe(false);
		});

		// The hub answers stale only for a boundary the transcript doesn't hold:
		// the thread was reset or rewritten since the read. Re-read it, as for
		// any stale cursor, with or without a cursor held.
		it.each([
			["with a cursor", "cursor-1"],
			["without one", null],
		] as const)("re-reads a thread whose page above the trimmed rows comes back stale %s", async (_held, cursor) => {
			const service = new FakeConversationService();
			service.openConv = makeConversation({ items: positionedRows(0, 600) });
			const store = createConversationStore();
			await store.getState().openProjected(service, "ref-1");
			store.setState({ olderCursor: cursor });
			store.getState().setFollowingLiveEnd(false);
			const reads = service.readProjectionCalls.length;
			service.olderItems = Promise.reject(
				new WireError("stale transcript cursor", -32020, { evenerErrorInfo: "transcriptItemCursorStale" }),
			) as never;
			await store.getState().loadOlder(service);
			expect(service.readProjectionCalls).toHaveLength(reads + 1);
		});

		// A stale held snapshot means the server's bounded update log no longer
		// covers the retained window, so the recovery re-read comes back marked
		// replacedHeldHistory: the store must adopt that window and its cursor
		// instead of merging. A merge keeps the older pages' stale content — an
		// item that changed while the client was disconnected still displays its
		// pre-change state — and advances the snapshot length past the skipped
		// update, so no later refresh can recover it.
		it("adopts the fresh window a stale-snapshot recovery returns, dropping held older pages", async () => {
			const service = new FakeConversationService();
			service.openConv = makeConversation({ items: positionedRows(100, 200) }, true);
			const store = createConversationStore();
			await store.getState().openProjected(service, "ref-1");
			store.setState({ olderCursor: "held-cursor" });
			store.getState().setFollowingLiveEnd(false);
			// Two older pages are loaded above the window. The second page's
			// row-7 is the item the server changed while this client was
			// disconnected; the held page still shows the pre-change content.
			service.olderItems = { items: positionedRows(50, 100), nextCursor: "held-page-2" };
			expect((await store.getState().loadOlder(service)).status).toBe("loaded");
			service.olderItems = { items: positionedRows(0, 50), nextCursor: undefined };
			expect((await store.getState().loadOlder(service)).status).toBe("loaded");
			expect(store.getState().conversation?.items).toHaveLength(200);

			// The recovery read: the same instance, the server's current
			// window, and the replacement signal.
			service.readProjectionResult = {
				conversation: makeConversation({ items: positionedRows(150, 200) }, true),
				olderCursor: "fresh-cursor",
				replacedHeldHistory: true,
			};
			store.setState({ draft: "draft survives the recovery" });
			await store.getState().rehydrate(service);

			// The held older pages are gone: the store adopted the fresh
			// window and cursor, and the draft survived.
			expect(store.getState().conversation?.items.map((row) => row.id)).toEqual(
				positionedRows(150, 200).map((row) => row.id),
			);
			expect(store.getState().olderCursor).toBe("fresh-cursor");
			expect(store.getState().draft).toBe("draft survives the recovery");

			// Re-paging with the fresh cursor returns the changed older item's
			// current content: the skipped update is recoverable.
			service.olderItems = {
				items: [{ kind: "user", id: "row-7", text: "row 7 finished", position: { entry: 7, item: 0 } }],
				nextCursor: undefined,
			};
			expect((await store.getState().loadOlder(service)).status).toBe("loaded");
			const changedRow = store.getState().conversation?.items.find((row) => row.id === "row-7");
			expect(changedRow?.kind === "user" ? changedRow.text : undefined).toBe("row 7 finished");
		});

		// The waiting input is no part of the replaced window: a recovery read
		// that could not tell what waits may not empty it.
		it("keeps the waiting input when the recovery read cannot tell what waits", async () => {
			const waiting = {
				queue: { revision: 4, depth: 1, texts: ["later"], ids: ["queue_1"], clientMutationIds: ["m-later"] },
				pendingMutations: [
					{
						clientMutationId: "m-later",
						method: "turn/queue",
						executionState: "accepted",
						projectionState: "pending",
						queueEntryIds: ["queue_1"],
						input: [{ type: "text", text: "later" }],
					},
				],
			};
			const service = new FakeConversationService();
			service.openConv = makeConversation({ items: positionedRows(100, 200), ...waiting }, true);
			const store = createConversationStore();
			await store.getState().openProjected(service, "ref-1");

			service.readProjectionResult = {
				conversation: makeConversation({ items: positionedRows(150, 200), waitingInputUnknown: true }, true),
				olderCursor: "fresh-cursor",
				replacedHeldHistory: true,
			};
			await store.getState().rehydrate(service);

			expect(store.getState().olderCursor).toBe("fresh-cursor");
			expect(store.getState().conversation).toMatchObject(waiting);
		});

		// A frame that lands while the recovery read is awaited is newer than
		// the read's snapshot: replacing the stale base must not discard the
		// frame's own content — a final message or tool completion that
		// arrived mid-read disappears until another refresh otherwise.
		it("keeps a frame that lands during the recovery read, on the replaced window", async () => {
			const service = new FakeConversationService();
			service.openConv = makeConversation({ items: positionedRows(100, 200) }, true);
			const store = createConversationStore();
			await store.getState().openProjected(service, "ref-1");
			store.getState().setFollowingLiveEnd(false);

			// The recovery read hangs until the test resolves it.
			let releaseRead!: (projection: ConversationReadProjection) => void;
			service.readProjectionBlock = new Promise((resolve) => {
				releaseRead = resolve;
			});
			const recovering = store.getState().rehydrate(service);
			// The final message lands while the recovery read is awaited: the
			// completed item in a turn the held model does not hold yet, in the
			// frame shape the wire delivers it. The turn itself is still open —
			// a settled turn scalar would owe the store its own reread by the
			// usage rule, which is not this test's race.
			service.notificationHandler?.(
				historyUpdated({
					items: [
						{
							id: "row-final",
							type: "userMessage",
							text: "row final message",
							status: "completed",
							turnId: "turn-final",
							position: { entry: 200, item: 0 },
						},
					],
				}),
			);
			releaseRead({
				conversation: makeConversation({ items: positionedRows(150, 200) }, true),
				olderCursor: "fresh-cursor",
				replacedHeldHistory: true,
			});
			await recovering;

			// The fresh window replaced the stale base, and the mid-read frame
			// survived on top of it.
			const rows = store.getState().conversation?.items.map((row) => row.id) ?? [];
			expect(rows).toEqual([...positionedRows(150, 200).map((row) => row.id), "row-final"]);
		});

		it.each([false, true])(
			"admits a reconnect catch-up read when a newer live history/updated lands mid-read (deltaOnly=%s)",
			async (deltaOnly) => {
				const service = new FakeConversationService();
				const initial = makeConversation(
					{
						status: { type: "active" },
						items: [{ kind: "user", id: "row-10", text: "before outage", position: { entry: 10, item: 0 } }],
					},
					true,
				);
				service.openConv = {
					...initial,
					history: initial.history && { ...initial.history, length: 10 },
				};
				const store = createConversationStore();
				await store.getState().openProjected(service, "ref-1");
				expect(store.getState().latestReadState).toBe("ready");

				// Drop and reconnect: the reconnect read carries missed rows 11-12 at snapshot length 12.
				store.getState().suspendProjected();
				expect(store.getState().latestReadState).toBe("unknown");
				let releaseRead!: (projection: ConversationReadProjection) => void;
				service.readProjectionBlock = new Promise((resolve) => {
					releaseRead = resolve;
				});
				const resuming = store.getState().resumeProjected(service, "ref-1");

				// A newer live frame at length 13 lands before the read publishes (e.g. while awaiting mutation reconciliation).
				service.notificationHandler?.(
					historyUpdated({
						snapshot: { incarnation: "inc-1", length: 13 },
						items: [
							{
								id: "row-13",
								transcriptKey: "row-13",
								type: "userMessage",
								text: "live after reconnect",
								status: "completed",
								turnId: "t-13",
								position: { entry: 13, item: 0 },
								version: 13,
							},
						],
					}),
				);
				service.notificationHandler?.(statusChanged({ type: "idle" }));
				expect(store.getState().conversation?.history?.length).toBe(13);

				const missedItems = [
					{
						id: "row-11",
						transcriptKey: "row-11",
						type: "userMessage" as const,
						text: "missed 11",
						status: "completed" as const,
						turnId: "t-11",
						position: { entry: 11, item: 0 },
						version: 11,
					},
					{
						id: "row-12",
						transcriptKey: "row-12",
						type: "userMessage" as const,
						text: "missed 12",
						status: "completed" as const,
						turnId: "t-12",
						position: { entry: 12, item: 0 },
						version: 12,
					},
				];
				const catchupConv = deltaOnly
					? makeConversation({ status: { type: "active" }, items: [] }, true)
					: makeConversation(
							{
								status: { type: "active" },
								items: [
									{ kind: "user", id: "row-10", text: "before outage", position: { entry: 10, item: 0 } },
									{ kind: "user", id: "row-11", text: "missed 11", position: { entry: 11, item: 0 } },
									{ kind: "user", id: "row-12", text: "missed 12", position: { entry: 12, item: 0 } },
								],
							},
							true,
						);
				releaseRead({
					conversation: {
						...catchupConv,
						history: catchupConv.history && { ...catchupConv.history, length: 12 },
					},
					olderCursor: null,
					...(deltaOnly ? { deltaOnly: true, changes: { items: missedItems } } : {}),
				});
				await resuming;

				expect(store.getState().latestReadState).toBe("ready");
				expect(store.getState().conversation?.items.map((row) => row.id)).toEqual([
					"row-10",
					"row-11",
					"row-12",
					"row-13",
				]);
				expect(store.getState().conversation?.status.type).toBe("idle");
				expect(store.getState().conversation?.history?.length).toBe(13);
				expect(store.getState().conversation?.history?.readLength).toBe(12);
			},
		);

		// A second hub on the way can deliver updates ahead of an answer that is
		// older than they are.
		describe("updates that overtake an older answer", () => {
			const row = (entry: number) => ({
				id: `row-${entry}`,
				transcriptKey: `row-${entry}`,
				type: "agentMessage" as const,
				text: `text ${entry}`,
				status: "completed" as const,
				turnId: "t-1",
				position: { entry, item: 0 },
				version: entry,
			});
			const update = (length: number, epoch = 1) =>
				historyUpdated({ epoch, snapshot: { incarnation: "inc-1", length }, items: [row(length)] });
			const readAt = (length: number, epoch = 1): MobileConversation => {
				const conversation = makeConversation(
					{ items: [{ kind: "user", id: "row-10", text: "read", position: { entry: 10, item: 0 } }] },
					true,
				);
				return { ...conversation, history: conversation.history && { ...conversation.history, length, epoch } };
			};
			const shown = (store: ReturnType<typeof createConversationStore>) =>
				store.getState().conversation?.items.map((each) => each.id);
			function heldRead(service: FakeConversationService) {
				let release!: (projection: ConversationReadProjection) => void;
				service.readProjectionBlock = new Promise((resolve) => {
					release = resolve;
				});
				return (conversation: MobileConversation) =>
					release({ conversation: { ...conversation, ref: "ref-1" }, olderCursor: null });
			}

			it("shows them after the first read of a session", async () => {
				const service = new FakeConversationService();
				const answer = heldRead(service);
				const store = createConversationStore();
				const opening = store.getState().openProjected(service, "ref-1");
				service.notificationHandler?.(update(11));
				service.notificationHandler?.(update(12));
				answer(readAt(11));
				await opening;
				expect(shown(store)).toEqual(["row-10", "row-12"]);
				service.notificationHandler?.(update(13));
				expect(shown(store)).toEqual(["row-10", "row-12", "row-13"]);
				expect(store.getState().latestReadState).toBe("ready");
			});

			it("shows them after the read that replaces an invalidated history", async () => {
				const service = new FakeConversationService();
				service.openConv = readAt(10);
				const store = createConversationStore();
				await store.getState().openProjected(service, "ref-1");
				const answer = heldRead(service);
				// The first update of the new epoch asks for the read.
				service.notificationHandler?.(update(11, 2));
				await vi.waitFor(() => expect(service.readProjectionCalls).toHaveLength(2));
				// An update during the read asks for one more, which is not answered here.
				heldRead(service);
				service.notificationHandler?.(update(12, 2));
				answer(readAt(11, 2));
				await vi.waitFor(() => expect(store.getState().conversation?.history).toMatchObject({ epoch: 2, length: 12 }));
				expect(shown(store)).toEqual(["row-10", "row-12"]);
			});
		});

		it("still discards a reconnect read whose snapshot predates entry history or an obsolete epoch", async () => {
			// Case 1: read length 9 predates entry length 10 even though a live frame advanced length to 13.
			const serviceA = new FakeConversationService();
			const initialA = makeConversation(
				{ items: [{ kind: "user", id: "row-10", text: "entry", position: { entry: 10, item: 0 } }] },
				true,
			);
			serviceA.openConv = { ...initialA, history: initialA.history && { ...initialA.history, length: 10 } };
			const storeA = createConversationStore();
			await storeA.getState().openProjected(serviceA, "ref-1");
			storeA.getState().suspendProjected();
			let releaseA!: (projection: ConversationReadProjection) => void;
			serviceA.readProjectionBlock = new Promise((resolve) => {
				releaseA = resolve;
			});
			const resumingA = storeA.getState().resumeProjected(serviceA, "ref-1");
			serviceA.notificationHandler?.(
				historyUpdated({
					snapshot: { incarnation: "inc-1", length: 13 },
					items: [
						{
							id: "row-13",
							transcriptKey: "row-13",
							type: "userMessage",
							text: "live 13",
							status: "completed",
							turnId: "t-13",
							position: { entry: 13, item: 0 },
							version: 13,
						},
					],
				}),
			);
			const staleConv = makeConversation(
				{ items: [{ kind: "user", id: "row-9", text: "stale 9", position: { entry: 9, item: 0 } }] },
				true,
			);
			releaseA({
				conversation: { ...staleConv, history: staleConv.history && { ...staleConv.history, length: 9 } },
				olderCursor: null,
			});
			await resumingA;
			expect(storeA.getState().latestReadState).toBe("unknown");
			expect(storeA.getState().conversation?.items.map((row) => row.id)).not.toContain("row-9");

			// Case 2: mid-read resync to epoch 2 rejects an epoch 1 read response.
			const serviceB = new FakeConversationService();
			serviceB.openConv = { ...initialA, history: initialA.history && { ...initialA.history, length: 10 } };
			const storeB = createConversationStore();
			await storeB.getState().openProjected(serviceB, "ref-1");
			storeB.getState().suspendProjected();
			let releaseB!: (projection: ConversationReadProjection) => void;
			serviceB.readProjectionBlock = new Promise((resolve) => {
				releaseB = resolve;
			});
			const resumingB = storeB.getState().resumeProjected(serviceB, "ref-1");
			serviceB.notificationHandler?.(historyUpdated({ epoch: 2, snapshot: { incarnation: "inc-1", length: 13 } }));
			const oldEpochConv = makeConversation(
				{ items: [{ kind: "user", id: "row-12", text: "old epoch", position: { entry: 12, item: 0 } }] },
				true,
			);
			releaseB({
				conversation: { ...oldEpochConv, history: oldEpochConv.history && { ...oldEpochConv.history, length: 12 } },
				olderCursor: null,
			});
			await resumingB;
			expect(storeB.getState().latestReadState).not.toBe("ready");
			expect(storeB.getState().canonicalSession()).toBeNull();
			expect(storeB.getState().conversation?.items.map((row) => row.id)).not.toContain("row-12");
		});

		// Overlapping rehydrates resolve by token: the newer read publishes,
		// the superseded one bails. Both finishing orders must leave the
		// newer read's window standing — a superseded read's frame log is
		// dead once a newer read takes over, so finishing it must not
		// resurrect or disturb the published state.
		it("resolves overlapping rehydrates when the older read finishes first", async () => {
			const service = new FakeConversationService();
			service.openConv = makeConversation({ items: positionedRows(100, 200) }, true);
			const store = createConversationStore();
			await store.getState().openProjected(service, "ref-1");
			store.getState().setFollowingLiveEnd(false);
			const readsBefore = service.readProjectionCalls.length;

			// Rehydrate A hangs, then a frame lands in its window.
			let releaseA!: (projection: ConversationReadProjection) => void;
			service.readProjectionBlock = new Promise((resolve) => {
				releaseA = resolve;
			});
			const readA = store.getState().rehydrate(service);
			await new Promise((resolve) => setTimeout(resolve, 0));
			expect(service.readProjectionCalls).toHaveLength(readsBefore + 1);
			service.notificationHandler?.(
				historyUpdated({
					items: [
						{
							id: "row-during-a",
							type: "userMessage",
							text: "row during a",
							status: "completed",
							turnId: "turn-a",
							position: { entry: 200, item: 0 },
						},
					],
				}),
			);

			// Rehydrate B supersedes A and hangs, then a frame lands in its window.
			let releaseB!: (projection: ConversationReadProjection) => void;
			service.readProjectionBlock = new Promise((resolve) => {
				releaseB = resolve;
			});
			const readB = store.getState().rehydrate(service);
			await new Promise((resolve) => setTimeout(resolve, 0));
			expect(service.readProjectionCalls).toHaveLength(readsBefore + 2);
			service.notificationHandler?.(
				historyUpdated({
					items: [
						{
							id: "row-during-b",
							type: "userMessage",
							text: "row during b",
							status: "completed",
							turnId: "turn-b",
							position: { entry: 201, item: 0 },
						},
					],
				}),
			);

			// A finishes first: superseded, it must publish nothing. B's
			// snapshot already carries A's frame as post-cut truth, and B's
			// own frame replays onto the replaced window.
			releaseA({
				conversation: makeConversation({ items: positionedRows(100, 200) }, true),
				olderCursor: "cursor-a",
			});
			releaseB({
				conversation: makeConversation(
					{
						items: [
							...positionedRows(150, 200),
							{
								kind: "user",
								id: "row-during-a",
								text: "row during a",
								position: { entry: 200, item: 0 },
							},
						],
					},
					true,
				),
				olderCursor: "cursor-b",
				replacedHeldHistory: true,
			});
			await Promise.all([readA, readB]);

			const rows = store.getState().conversation?.items.map((row) => row.id) ?? [];
			expect(rows).toEqual([...positionedRows(150, 200).map((row) => row.id), "row-during-a", "row-during-b"]);
		});

		it("resolves overlapping rehydrates when the newer read finishes first", async () => {
			const service = new FakeConversationService();
			service.openConv = makeConversation({ items: positionedRows(100, 200) }, true);
			const store = createConversationStore();
			await store.getState().openProjected(service, "ref-1");
			store.getState().setFollowingLiveEnd(false);

			// Rehydrate A hangs; rehydrate B supersedes it and hangs.
			let releaseA!: (projection: ConversationReadProjection) => void;
			service.readProjectionBlock = new Promise((resolve) => {
				releaseA = resolve;
			});
			const readA = store.getState().rehydrate(service);
			await new Promise((resolve) => setTimeout(resolve, 0));
			let releaseB!: (projection: ConversationReadProjection) => void;
			service.readProjectionBlock = new Promise((resolve) => {
				releaseB = resolve;
			});
			const readB = store.getState().rehydrate(service);
			await new Promise((resolve) => setTimeout(resolve, 0));
			// A frame lands in B's window.
			service.notificationHandler?.(
				historyUpdated({
					items: [
						{
							id: "row-during-b",
							type: "userMessage",
							text: "row during b",
							status: "completed",
							turnId: "turn-b",
							position: { entry: 201, item: 0 },
						},
					],
				}),
			);

			// B finishes first with the replacement window: it publishes.
			releaseB({
				conversation: makeConversation({ items: positionedRows(150, 200) }, true),
				olderCursor: "cursor-b",
				replacedHeldHistory: true,
			});
			await readB;
			const afterB = store.getState().conversation?.items.map((row) => row.id) ?? [];
			expect(afterB).toEqual([...positionedRows(150, 200).map((row) => row.id), "row-during-b"]);

			// A finishes last with a different, older window: it must bail on
			// the token and leave B's published state untouched.
			releaseA({
				conversation: makeConversation({ items: positionedRows(120, 170) }, true),
				olderCursor: "cursor-a",
			});
			await readA;
			const rows = store.getState().conversation?.items.map((row) => row.id) ?? [];
			expect(rows).toEqual([...positionedRows(150, 200).map((row) => row.id), "row-during-b"]);
		});

		// The hub answers the page before the transcript's first item with an
		// empty, exhausted page: nothing is older, so the trim is spent.
		it("stops paging when the page above the trimmed rows is empty and exhausted", async () => {
			const service = new FakeConversationService();
			service.openConv = makeConversation({ items: positionedRows(0, 600) });
			const store = createConversationStore();
			await store.getState().openProjected(service, "ref-1");
			store.getState().setFollowingLiveEnd(false);
			const reads = service.readProjectionCalls.length;
			service.olderItems = { turnsPage: { data: [] }, hasEarlierItems: false };
			await store.getState().loadOlder(service);
			expect(service.readProjectionCalls).toHaveLength(reads);
			expect(store.getState().trimmedAbove).toBe(false);
			expect(store.getState().olderCursor).toBeNull();
			expect(await store.getState().loadOlder(service)).toEqual({ status: "ignored" });
		});

		it("enforces a 500-item retained cap at the store level", async () => {
			const service = new FakeConversationService();
			// Generate 600 items from loadOlder; only 500 should be retained.
			const manyItems = Array.from({ length: 600 }, (_, i) => ({
				kind: "user" as const,
				id: `item-${i}`,
				text: `msg ${i}`,
			}));
			service.olderItems = { items: manyItems, nextCursor: undefined };
			const store = createConversationStore();
			await store.getState().open(service, "ref-1");
			// Set a cursor so loadOlder has a page to request.
			store.setState({ olderCursor: "cursor-1" });
			await store.getState().loadOlder(service);
			const conv = store.getState().conversation;
			expect(conv).not.toBeNull();
			// The store should cap retained items at 500.
			expect(conv?.items.length).toBeLessThanOrEqual(500);
		});

		it("I7: prepends older items and retains the newest live tail at cap", async () => {
			const service = new FakeConversationService();
			// Create 600 existing items + 600 older items = 1200 total. Cap is 500.
			// Prepend ordering should keep the newest 500 (the live tail at the end
			// of the merged array), so the most recent items remain visible.
			const existingItems = Array.from({ length: 600 }, (_, i) => ({
				kind: "user" as const,
				id: `existing-${i}`,
				text: `existing ${i}`,
			}));
			const olderItems = Array.from({ length: 600 }, (_, i) => ({
				kind: "user" as const,
				id: `older-${i}`,
				text: `older ${i}`,
			}));
			service.openConv = makeConversation({ items: existingItems });
			service.olderItems = { items: olderItems, nextCursor: undefined };
			const store = createConversationStore();
			await store.getState().open(service, "ref-1");
			// Set a cursor so loadOlder has a page to request.
			store.setState({ olderCursor: "cursor-1" });
			// open() caps existing items to 500 (newest)
			expect(store.getState().conversation?.items.length).toBe(500);
			await store.getState().loadOlder(service);
			const conv = store.getState().conversation;
			expect(conv?.items.length).toBe(500);
			// The newest items (from existing) should be at the tail, since
			// we trim from the oldest (front) in prepend mode to retain the
			// live tail.
			expect(conv?.items[499]?.id).toBe("existing-599");
		});

		// A trim is "the cap discarded rows", not "the final count reached the
		// cap": capItems slices to the newest RETAINED_ITEM_CAP rows and then
		// drops a leading attachment whose source fell off the cut, so a full
		// merge that drops an orphan ends below the cap.
		const pairSource = {
			kind: "user" as const,
			id: "src-1",
			text: "source row",
		};
		const pairAttachment = {
			kind: "attachments" as const,
			id: "src-1:attachments",
			items: [{ id: "img-1", src: "data:image/png;base64,AAA" }],
		};
		const fillers = (count: number) =>
			Array.from({ length: count }, (_, i) => ({
				kind: "user" as const,
				id: `filler-${i}`,
				text: `filler ${i}`,
			}));

		it("keeps paging when the cap discards a whole page while following, even though the orphan drop leaves the count below the cap", async () => {
			const service = new FakeConversationService();
			// Open with 502 rows whose 500-cut splits the pair: the attachment
			// survives the slice as its first row (index 2 of 502, the first the
			// newest-500 slice keeps), its source one slot earlier does not, and
			// the orphan drop leaves 499 retained rows.
			service.openConv = makeConversation({
				items: [{ kind: "user" as const, id: "head", text: "head row" }, pairSource, pairAttachment, ...fillers(499)],
			});
			const store = createConversationStore();
			await store.getState().open(service, "ref-1");
			expect(store.getState().conversation?.items.length).toBe(499);
			store.setState({ olderCursor: "cursor-1" });
			// The page is the split pair again: the cap cuts the source and the
			// orphan drop removes the attachment, so this load retains nothing.
			service.olderItems = {
				items: [pairSource, pairAttachment],
				nextCursor: "cursor-2",
				hasEarlierItems: true,
			};
			await store.getState().loadOlder(service);
			const conv = store.getState().conversation;
			expect(conv?.items.some((row) => row.id === "src-1" || row.id === "src-1:attachments")).toBe(false);
			// Paging goes on: the page landed while the reader followed the live
			// end, so the cap trimmed it, and the next page names the oldest row
			// kept.
			expect(store.getState().olderCursor).toBe("cursor-2");
			expect(store.getState().trimmedAbove).toBe(true);
			expect(store.getState().hasEarlierItems).toBe(true);
		});

		it("keeps paging after a merge the cap did not trim, even when the retained count reaches the cap", async () => {
			const { service, store } = await openedStore(makeConversation({ items: fillers(499) }));
			store.setState({ olderCursor: "cursor-1" });
			// One older row: the merged projection reaches exactly the cap and
			// the pre-cap set never overflowed it, so the wire's own paging
			// signal stands.
			service.olderItems = {
				items: [pairSource],
				nextCursor: "cursor-2",
				hasEarlierItems: true,
			};
			await store.getState().loadOlder(service);
			const conv = store.getState().conversation;
			expect(conv?.items[0]?.id).toBe("src-1");
			expect(store.getState().olderCursor).toBe("cursor-2");
			expect(store.getState().hasEarlierItems).toBe(true);
		});
	});
});
