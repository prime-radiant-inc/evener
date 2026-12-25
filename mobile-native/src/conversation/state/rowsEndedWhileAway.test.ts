import type { ThreadItem, Turn } from "@evener/appwire-client";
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

const COMMANDS = 60;
const PAGE = 40;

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

/** A phone that saw 60 commands of a turn begin, and reads again after they
 * ended unseen: the answer holds the newest 40 and names nothing else. */
async function returnAfterTheyEnded(pageBefore: boolean, answers = true) {
	const { store, service } = await openProjectedThreadWith(
		makeThread({ turns: [turn([], "inProgress")], evener: evenerWith({ activeTurnId: "t1" }) }),
		true,
	);
	store.getState().applyNotification(
		historyUpdated({
			snapshot: { incarnation: "inc-1", length: 5 },
			items: commands(0, COMMANDS, "inProgress"),
		}),
	);
	const capabilities = { ...ALL_TRUE_CAPS, pageBefore };
	const thread = makeThread({
		turns: [turn(commands(COMMANDS - PAGE, COMMANDS, "completed"), "completed")],
		evener: evenerWith({ capabilities }),
	});
	service.readProjectionResult = {
		...makeReadProjectionResult(thread, capabilities, { length: 9 }),
		olderCursor: "above the window",
	};
	service.loadOlder = async (cursor, before) => {
		service.olderRequests.push({ cursor, ...(before ? { before } : {}) });
		if (!answers) throw new Error("away again");
		return {
			turnsPage: {
				...V6_HISTORY_BASELINE,
				snapshot: { incarnation: "inc-1", length: 9 },
				data: [turn(commands(0, COMMANDS - PAGE, "completed"), "completed")],
			},
		};
	};
	await store.getState().resumeProjected(service, "ref-1");
	const unfinished = () =>
		(store.getState().conversation?.turns ?? [])
			.flatMap(({ items }) => items)
			.filter(({ status }) => status === "inProgress").length;
	return { store, service, unfinished };
}

describe("rows that ended while no update reached the phone", () => {
	it.each([true, false])(
		"are read again when the read does not name them (page from a row: %s)",
		async (pageBefore) => {
			const { store, service, unfinished } = await returnAfterTheyEnded(pageBefore);
			await expect.poll(unfinished).toBe(0);
			expect(service.olderRequests).toEqual([
				pageBefore ? { cursor: null, before: { entry: 2, item: COMMANDS - PAGE } } : { cursor: "above the window" },
			]);
			expect(store.getState().conversation?.turns.flatMap(({ items }) => items)).toHaveLength(COMMANDS);
			expect(store.getState().loadingOlder).toBe(false);
		},
	);

	it("are read again after the next read when their page fails, and the failure is not shown", async () => {
		const { store, service, unfinished } = await returnAfterTheyEnded(true, false);
		await expect.poll(() => service.olderRequests.length).toBe(1);
		expect(unfinished()).toBe(COMMANDS - PAGE);
		await store.getState().rehydrate(service);
		await expect.poll(() => service.olderRequests.length).toBe(2);
		expect(store.getState().error).toBeNull();
	});
});
