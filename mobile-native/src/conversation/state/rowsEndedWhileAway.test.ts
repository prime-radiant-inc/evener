import type { ThreadItem, ThreadItemPosition, Turn } from "@evener/appwire-client";
import { describe, expect, it } from "vitest";
import {
	ALL_TRUE_CAPS,
	evenerWith,
	historyUpdated,
	makeReadProjectionResult,
	makeThread,
	makeTurn,
	openProjectedThreadWith,
	V6_HISTORY_BASELINE,
} from "./conversationTestUtils";

const PAGE = 40;
const RECORD = { ...V6_HISTORY_BASELINE, snapshot: { incarnation: "inc-1", length: 9 } };

const commands = (from: number, to: number, status: "inProgress" | "completed"): ThreadItem[] =>
	Array.from({ length: to - from }, (_, i) => ({
		type: "commandExecution",
		id: `c${from + i}`,
		transcriptKey: `c${from + i}`,
		turnId: "t1",
		toolName: "shell",
		position: { entry: 2, item: from + i },
		version: status === "completed" ? 9 : 2,
		status,
	}));

const turn = (items: ThreadItem[], status: Turn["status"]) => makeTurn({ id: "t1", status, items });

type Hub = { byPosition?: boolean; pageBefore?: boolean };

/** A phone that saw some commands of a turn begin, and reads again after they
 * and all later ones ended unseen: the answer holds the newest and names
 * nothing else. */
async function returnAfterTheyEnded(began: number, recorded: number, { byPosition = false, pageBefore = true }: Hub) {
	const { store, service } = await openProjectedThreadWith(
		makeThread({ turns: [turn([], "inProgress")], evener: evenerWith({ activeTurnId: "t1" }) }),
		true,
	);
	store.getState().applyNotification(
		historyUpdated({
			snapshot: { incarnation: "inc-1", length: 5 },
			items: commands(0, began, "inProgress"),
		}),
	);
	const capabilities = { ...ALL_TRUE_CAPS, pageBefore };
	const thread = makeThread({
		turns: [turn(commands(recorded - PAGE, recorded, "completed"), "completed")],
		evener: evenerWith({ capabilities }),
	});
	const cursorAt = (item: number) => `above ${item}`;
	service.readProjectionResult = {
		...makeReadProjectionResult(thread, capabilities, { length: 9 }),
		olderCursor: cursorAt(recorded - PAGE),
	};
	const hub = { answers: true };
	service.loadOlder = async (cursor, before) => {
		service.olderRequests.push({ cursor, ...(before ? { before } : {}) });
		if (!hub.answers) throw new Error("away again");
		const end = before?.item ?? Number(cursor?.split(" ")[1]);
		const start = Math.max(0, end - PAGE);
		return {
			turnsPage: {
				...RECORD,
				data: [turn(commands(start, end, "completed"), "completed")],
				...(start > 0 ? { nextCursor: cursorAt(start) } : {}),
			},
		};
	};
	if (byPosition) {
		service.recordedRows = (positions: ThreadItemPosition[]) => {
			if (!hub.answers) throw new Error("away again");
			return { ...RECORD, items: positions.flatMap(({ item }) => commands(item, item + 1, "completed")) };
		};
	}
	const unfinished = () =>
		(store.getState().conversation?.turns ?? [])
			.flatMap(({ items }) => items)
			.filter(({ status }) => status === "inProgress").length;
	const comeBack = () => store.getState().resumeProjected(service, "ref-1");
	return { store, service, hub, unfinished, comeBack };
}

describe("rows that ended while no update reached the phone", () => {
	it.each([
		{ name: "close to the window", began: 60, recorded: 60, requests: 1 },
		{ name: "far above the window", began: 60, recorded: 600, requests: 1 },
		{ name: "more than one request may name", began: 100, recorded: 600, requests: 2 },
	])("are asked for by position: $name", async ({ began, recorded, requests }) => {
		const { store, service, unfinished, comeBack } = await returnAfterTheyEnded(began, recorded, { byPosition: true });
		await comeBack();
		await expect.poll(unfinished).toBe(0);
		expect(service.rowRequests).toHaveLength(requests);
		expect(service.olderRequests).toEqual([]);
		expect(store.getState().loadingOlder).toBe(false);
	});

	it.each([true, false])("are paged for on an older hub (page from a row: %s)", async (pageBefore) => {
		const { store, service, unfinished, comeBack } = await returnAfterTheyEnded(60, 60, { pageBefore });
		await comeBack();
		await expect.poll(unfinished).toBe(0);
		expect(service.olderRequests).toHaveLength(1);
		expect(store.getState().conversation?.turns.flatMap(({ items }) => items)).toHaveLength(60);
		expect(store.getState().loadingOlder).toBe(false);
	});

	it.each([true, false])(
		"are reached by a later read when an older hub's pages do not get there (page from a row: %s)",
		async (pageBefore) => {
			const { store, service, unfinished, comeBack } = await returnAfterTheyEnded(60, 600, { pageBefore });
			await comeBack();
			// Asking for the rows by position came first, and was one of ten requests.
			await expect.poll(() => service.olderRequests.length).toBe(9);
			expect(unfinished()).toBe(60);
			await store.getState().rehydrate(service);
			await expect.poll(unfinished).toBe(0);
			expect(service.olderRequests.length).toBeLessThan(20);
		},
	);

	it.each([true, false])(
		"are read again after the next read when the request fails, which is not shown (by position: %s)",
		async (byPosition) => {
			const { store, service, hub, unfinished, comeBack } = await returnAfterTheyEnded(60, 60, { byPosition });
			hub.answers = false;
			await comeBack();
			await expect.poll(() => service.olderRequests.length + service.rowRequests.length).toBe(1);
			expect(unfinished()).toBe(60 - PAGE);
			hub.answers = true;
			await store.getState().rehydrate(service);
			await expect.poll(unfinished).toBe(0);
			expect(store.getState().error).toBeNull();
		},
	);

	it("take one request with each read while they go on", async () => {
		const { store, service, unfinished, comeBack } = await returnAfterTheyEnded(60, 600, { byPosition: true });
		service.recordedRows = (positions) => ({
			...RECORD,
			items: positions.flatMap(({ item }) => commands(item, item + 1, "inProgress")),
		});
		await comeBack();
		await store.getState().rehydrate(service);
		await expect.poll(() => service.rowRequests.length).toBe(2);
		expect(unfinished()).toBe(60);
	});
});
