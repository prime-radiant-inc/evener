// The live overlay across the store's own merges: a row the overlay supplies
// stays the overlay's, whatever read, page or frame the store folds in.

import type { AnyNotification, OverlayItem, Thread, ThreadItem } from "@evener/appwire-client";
import { hydrateThread } from "@evener/appwire-client";
import { describe, expect, it } from "vitest";
import { projectConversation } from "../../projectedRows";
import type { ConversationReadProjection } from "../services/conversation";
import { createConversationStore } from "./conversation";
import {
	FakeConversationService,
	historyUpdated,
	makeControlledRead,
	makeThread,
	makeTurn,
	readServing,
	runningTurnThread,
	turnsPage,
} from "./conversationTestUtils";

type Store = ReturnType<typeof createConversationStore>;

function recorded(item: ThreadItem, entry: number): ThreadItem {
	return { turnId: "t1", transcriptKey: `key-${item.id}`, position: { entry, item: 0 }, version: entry + 1, ...item };
}

const question = recorded({ type: "userMessage", id: "question", text: "Question" }, 1);
const answer = recorded(
	{ type: "agentMessage", id: "answer", callId: "call-1", text: "One two", status: "completed" },
	4,
);
const runningTool = recorded(
	{ type: "commandExecution", id: "tool", callId: "call-t", toolName: "shell", status: "inProgress" },
	2,
);

function previewOverlay(text: string): OverlayItem {
	return {
		key: "preview:call-1",
		kind: "preview",
		turnId: "t1",
		callId: "call-1",
		item: { type: "agentMessage", id: "preview:call-1", turnId: "t1", callId: "call-1", text, status: "inProgress" },
	};
}

function toolOverlay(output: string): OverlayItem {
	return {
		key: "tool:key-tool",
		kind: "tool",
		turnId: "t1",
		callId: "call-t",
		historyKey: "key-tool",
		item: {
			type: "commandExecution",
			id: "tool:key-tool",
			turnId: "t1",
			callId: "call-t",
			output,
			status: "inProgress",
		},
	};
}

const noticeOverlay: OverlayItem = {
	key: "notice:1",
	kind: "notice",
	turnId: "t1",
	anchor: { entry: 2, item: 0 },
	item: { type: "warning", id: "notice:1", turnId: "t1", text: "Notice" },
};

function served(
	thread: Thread,
	length: number,
	overlay: OverlayItem[] = [],
	olderCursor: string | null = null,
): ConversationReadProjection {
	return readServing(
		projectConversation(
			hydrateThread(
				{ thread, bootGeneration: "1", epoch: 1, snapshot: { incarnation: "inc-1", length }, overlay },
				"ref-1",
				0,
			),
		),
		olderCursor,
	);
}

function running(items: ThreadItem[], length: number, overlay: OverlayItem[] = []): ConversationReadProjection {
	return served(runningTurnThread(items), length, overlay);
}

function settled(items: ThreadItem[], length: number): ConversationReadProjection {
	return served(makeThread({ status: { type: "idle" }, turns: [makeTurn({ id: "t1", items })] }), length);
}

async function opened(read: ConversationReadProjection): Promise<{ store: Store; service: FakeConversationService }> {
	const service = new FakeConversationService();
	service.readProjectionResult = read;
	const store = createConversationStore();
	await store.getState().openProjected(service, "ref-1");
	return { store, service };
}

async function reread(store: Store, service: FakeConversationService, read: ConversationReadProjection): Promise<void> {
	service.readProjectionResult = read;
	await store.getState().rehydrate(service);
}

function upsert(store: Store, item: OverlayItem): void {
	store.getState().applyNotification({
		method: "overlay/upserted",
		params: { threadId: "thread-1", ref: "ref-1", item },
	} as AnyNotification);
}

function append(store: Store, key: string, field: string, delta: string): void {
	store.getState().applyNotification({
		method: "overlay/delta",
		params: { threadId: "thread-1", ref: "ref-1", key, field, delta },
	} as AnyNotification);
}

function messages(store: Store): { id: string; text: string }[] {
	return (store.getState().conversation?.items ?? []).flatMap((row) =>
		row.kind === "assistant" ? [{ id: row.id, text: row.markdown }] : [],
	);
}

function modelItems(store: Store, id: string) {
	return (store.getState().conversation?.turns ?? []).flatMap((turn) => turn.items).filter((item) => item.id === id);
}

describe("live overlay across store merges", () => {
	it("shows a streaming answer once after a read that carries it, and only the recorded answer after a reconnect", async () => {
		const { store, service } = await opened(running([question], 2));
		service.readProjectionResult = running([question], 2, [previewOverlay("One")]);
		const read = makeControlledRead(service);
		const pending = store.getState().rehydrate(service);
		await read.ready();
		upsert(store, previewOverlay(""));
		append(store, "preview:call-1", "text", "One");
		read.release();
		await pending;
		expect(messages(store)).toEqual([{ id: "preview:call-1", text: "One" }]);

		append(store, "preview:call-1", "text", " two");
		expect(messages(store)).toEqual([{ id: "preview:call-1", text: "One two" }]);

		service.readProjectionResult = settled([question, answer], 5);
		const reconnect = store.getState().rehydrate(service);
		await read.ready(2);
		read.release();
		await reconnect;
		expect(messages(store)).toEqual([{ id: "answer", text: "One two" }]);
	});

	it("drops a streaming answer the next read no longer carries", async () => {
		const { store, service } = await opened(running([question], 2));
		await reread(store, service, running([question], 2, [previewOverlay("One")]));
		await reread(store, service, settled([question], 3));
		expect(messages(store)).toEqual([]);
	});

	it("shows a streaming answer once after an older page lands", async () => {
		const { store, service } = await opened(running([question], 2, [previewOverlay("One")]));
		store.setState({ olderCursor: "cursor-1" });
		service.olderItems = {
			turnsPage: {
				...turnsPage([
					makeTurn({ id: "t0", items: [recorded({ type: "userMessage", id: "old", turnId: "t0", text: "Old" }, 0)] }),
				]),
				bootGeneration: "1",
				epoch: 1,
				snapshot: { incarnation: "inc-1", length: 2 },
			},
		};
		expect((await store.getState().loadOlder(service)).status).toBe("loaded");
		append(store, "preview:call-1", "text", " two");
		expect(messages(store)).toEqual([{ id: "preview:call-1", text: "One two" }]);
		expect(modelItems(store, "old")).toHaveLength(1);

		await reread(store, service, settled([question, answer], 5));
		expect(messages(store)).toEqual([{ id: "answer", text: "One two" }]);
	});

	it("keeps a running answer's earlier rows through incremental updates and a read of only the newest ones", async () => {
		const steps = [1, 2, 3, 4].map((entry) =>
			recorded({ type: "agentMessage", id: `step-${entry}`, text: `Step ${entry}`, status: "completed" }, entry),
		);
		const { store, service } = await opened(running(steps.slice(0, 3), 4));
		const held = () => messages(store).map((row) => row.id);
		store.getState().applyNotification(
			historyUpdated({
				snapshot: { incarnation: "inc-1", length: 5 },
				turns: [{ id: "t1", status: "inProgress", itemsView: "full", version: 5 }],
				items: steps.slice(3),
			}),
		);
		expect(held()).toEqual(["step-1", "step-2", "step-3", "step-4"]);

		await reread(store, service, served(runningTurnThread(steps.slice(2)), 5, [], "older-items"));
		expect(held()).toEqual(["step-1", "step-2", "step-3", "step-4"]);
	});

	it("keeps a streaming answer the overlay still holds when a turn frame omits a recorded row", async () => {
		const { store, service } = await opened(running([question, runningTool], 3, [previewOverlay("One")]));
		store.getState().applyNotification(
			historyUpdated({
				snapshot: { incarnation: "inc-1", length: 4 },
				turns: [{ id: "t1", status: "inProgress", itemsView: "full", version: 4 }],
				items: [{ ...question, version: 4 }],
			}),
		);
		expect(modelItems(store, "tool")).toHaveLength(1);
		append(store, "preview:call-1", "text", " two");
		expect(messages(store)).toEqual([{ id: "preview:call-1", text: "One two" }]);

		await reread(store, service, settled([question, answer], 5));
		expect(messages(store)).toEqual([{ id: "answer", text: "One two" }]);
	});

	it("returns a tool to its recorded state once a read carries no execution state for it", async () => {
		const { store, service } = await opened(running([question, runningTool], 3));
		await reread(store, service, running([question, runningTool], 3, [toolOverlay("partial")]));
		expect(modelItems(store, "tool")[0]?.output).toBe("partial");
		append(store, "tool:key-tool", "output", " more");
		expect(modelItems(store, "tool")[0]?.output).toBe("partial more");

		// A delta read names only what changed since the held snapshot.
		await reread(store, service, { ...running([], 3), deltaOnly: true });
		const tools = modelItems(store, "tool");
		expect(tools).toHaveLength(1);
		expect(tools[0]?.output).toBeUndefined();
		expect(tools[0]?.overlayKey).toBeUndefined();
	});

	it("shows a live notice once while the overlay holds it and not after", async () => {
		const { store, service } = await opened(running([question], 2));
		await reread(store, service, running([question], 2, [noticeOverlay]));
		append(store, "preview:call-1", "text", "");
		upsert(store, previewOverlay("One"));
		expect(modelItems(store, "notice:1")).toHaveLength(1);
		await reread(store, service, settled([question, answer], 5));
		expect(modelItems(store, "notice:1")).toEqual([]);
	});
});
