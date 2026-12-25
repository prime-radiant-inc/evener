import type { AnyNotification, SnapshotIdentity, ThreadItem } from "@evener/appwire-client";
import { describe, expect, it } from "vitest";
import {
	ALL_TRUE_CAPS,
	evenerWith,
	historyUpdated,
	makeReadProjectionResult,
	makeThread,
	makeTurn,
	openProjectedThreadWith,
} from "./conversationTestUtils";

const INCARNATION = "inc-1";
const command = (item: number, version: number, status: "inProgress" | "completed"): ThreadItem => ({
	type: "commandExecution",
	id: `c${item}`,
	transcriptKey: `c${item}`,
	turnId: "t1",
	toolName: "shell",
	position: { entry: 2, item },
	version,
	status,
});
const update = (length: number, ...items: ThreadItem[]) =>
	historyUpdated({ snapshot: { incarnation: INCARNATION, length }, items });
const resync: AnyNotification = { method: "evener/thread/resync", params: { threadId: "t1", ref: "ref-1" } };

/** A phone at length 5 that holds two running commands. The first one's end is
 * recorded at length 6 and never sent; the hub's reads name what changed since
 * the length that they are asked with. */
async function phoneThatMissesAnEnd() {
	const conversation = makeThread({
		turns: [makeTurn({ id: "t1", status: "inProgress" })],
		evener: evenerWith({ activeTurnId: "t1" }),
	});
	const { store, service } = await openProjectedThreadWith(conversation, true);
	const deliver = (frame: AnyNotification) => {
		const params = frame.params as { threadId?: string };
		service.notificationHandler?.({ ...frame, params: { ...params, threadId: conversation.id } } as AnyNotification);
	};
	deliver(update(5, command(0, 2, "inProgress"), command(1, 2, "inProgress")));
	const asked: (SnapshotIdentity | undefined)[] = [];
	const hub = { answers: false };
	service.readProjection = async (_ref: string, held?: SnapshotIdentity) => {
		asked.push(held);
		if (!hub.answers) throw new Error("away");
		const length = 7;
		return {
			...makeReadProjectionResult(conversation, ALL_TRUE_CAPS, { length }),
			changes: { turns: [], items: held !== undefined && held.length < 6 ? [command(0, 6, "completed")] : [] },
		};
	};
	const status = (item: number) =>
		store
			.getState()
			.conversation?.turns.flatMap(({ items }) => items)
			.find(({ id }) => id === `c${item}`)?.status;
	return { store, service, hub, asked, deliver, status };
}

describe("updates that arrive across a gap", () => {
	it("are shown at once and leave what was missed to the next read", async () => {
		const { store, service, hub, asked, deliver, status } = await phoneThatMissesAnEnd();
		deliver(resync);
		deliver(update(7, command(1, 7, "completed")));
		expect(status(1)).toBe("completed");
		await expect.poll(() => store.getState().latestReadState).toBe("error");
		expect(asked).toHaveLength(1);
		expect(status(0)).toBe("inProgress");

		hub.answers = true;
		await store.getState().rehydrate(service);
		expect(status(0)).toBe("completed");
		expect(status(1)).toBe("completed");

		// The gap is closed: the next read asks from where the last one ended.
		await store.getState().rehydrate(service);
		expect(asked.at(-1)).toEqual({ incarnation: INCARNATION, length: 7 });
	});

	it("do not hide what was missed when a reconnect's read fails", async () => {
		const { store, service, hub, asked, deliver, status } = await phoneThatMissesAnEnd();
		const read = service.readProjection;
		service.readProjection = async (ref: string, held?: SnapshotIdentity) => {
			if (asked.length === 0) deliver(update(7, command(1, 7, "completed")));
			return (read as (ref: string, held?: SnapshotIdentity) => ReturnType<typeof read>)(ref, held);
		};
		await store.getState().resumeProjected(service, "ref-1");
		expect(status(0)).toBe("inProgress");
		hub.answers = true;
		await store.getState().resumeProjected(service, "ref-1");
		expect(status(0)).toBe("completed");
	});

	it("keep a gap open that opened while a read was out", async () => {
		const { store, service, hub, asked, deliver } = await phoneThatMissesAnEnd();
		hub.answers = true;
		const read = service.readProjection as (
			ref: string,
			held?: SnapshotIdentity,
		) => ReturnType<typeof service.readProjection>;
		service.readProjection = async (ref: string, held?: SnapshotIdentity) => {
			const answer = await read(ref, held);
			if (asked.length === 1) {
				deliver(resync);
				deliver(update(12, command(1, 12, "completed")));
				hub.answers = false;
			}
			return answer;
		};
		await store.getState().rehydrate(service);
		await expect.poll(() => asked.length).toBe(2);
		expect(asked[1]).toEqual({ incarnation: INCARNATION, length: 7 });
	});
});
