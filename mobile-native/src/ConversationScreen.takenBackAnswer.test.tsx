import {
	ConversationScreenProps,
	SessionScreen,
	field,
	harness,
	mount,
	navigation,
	thread,
	type,
} from "./conversationScreenHarnessTestUtils";

// An answer that waits in the phone's outbox and is taken back, on the real
// ConversationScreen over the durable runtime. Only native edges are mocked.
import { WireError } from "@evener/appwire-client";
import { act, type ReactTestRenderer } from "react-test-renderer";
import { beforeEach, expect, it, vi } from "vitest";
import { getNativeMutationRuntime, nativeMutationTargetKey } from "./nativeMutationRuntime";
import { dropped as droppedConnection, pressable, settle } from "./renderNative.testkit";
import { queueHosts } from "./QueueSheet";
import { sheetKey } from "./sheet/sheetHosts";
import { QuestionDock } from "./session/QuestionDock";
import { ghostStates, press } from "./conversationScreenTestUtils";

type Route = ConversationScreenProps["route"];
const SEND_OFFLINE = "Send answer when you're back online";

beforeEach(() => {
	vi.stubGlobal("requestAnimationFrame", (frame: (time: number) => void) => {
		frame(0);
		return 0;
	});
});

/** The connection drops, or comes back with the same client. */
async function reach(tree: ReactTestRenderer, route: Route, live: boolean) {
	harness.connection = live
		? { ...harness.connection, state: "ready", downSince: null }
		: { ...harness.connection, ...droppedConnection(harness.connection) };
	act(() => tree.update(<SessionScreen route={route} navigation={navigation} />));
	await settle();
}
const key = (ref: string) => nativeMutationTargetKey("hub-1", ref);
const held = (ref: string) => getNativeMutationRuntime().read(key(ref));
const docks = (tree: ReactTestRenderer) => tree.root.findAll((node) => node.type === QuestionDock).length;
const sendDisabled = (tree: ReactTestRenderer, label: string) =>
	pressable(tree, label)?.props.accessibilityState.disabled;

/** Takes the waiting answer back with its row's own action. */
async function takeBack(ref: string, action: "edit" | "cancel") {
	const host = queueHosts.get(sheetKey("hub-1", ref));
	const row = host?.ghosts.find((ghost) => ghost.menu.includes(action));
	if (!host || !row) throw new Error("no waiting answer to take back");
	await act(async () => {
		await host.act(row, action);
	});
	await settle();
	expect((await held(ref)).outbox).toEqual([]);
}

/** Answers the question offline; the answer waits in the outbox. */
async function answerOffline(ref: string) {
	const mounted = await mount(thread(ref, "awaiting", true));
	await reach(mounted.tree, mounted.route, false);
	await press(mounted.tree, "Drop them");
	await press(mounted.tree, SEND_OFFLINE);
	const { outbox } = await held(ref);
	expect(outbox).toHaveLength(1);
	expect(docks(mounted.tree)).toBe(0);
	return { ...mounted, id: outbox[0].clientMutationId };
}

it("offers the question again when its waiting answer is removed, and sends the next answer once", async () => {
	const ref = "ref-answer-removed";
	const { tree, hub, route } = await answerOffline(ref);
	await takeBack(ref, "cancel");
	expect(docks(tree)).toBe(1);

	await press(tree, SEND_OFFLINE);
	expect((await held(ref)).outbox).toHaveLength(1);
	expect(docks(tree)).toBe(0);
	await reach(tree, route, true);
	await vi.waitFor(() => expect(hub.mutations()).toHaveLength(1));
});

it("offers the question again when an answer that waits for a read is removed while connected", async () => {
	const ref = "ref-answer-gated";
	const { tree, hub } = await mount(thread(ref, "awaiting", true));
	// The session's messages wait for its next read: nothing is dispatchable.
	const gate = vi.spyOn(getNativeMutationRuntime().storage, "nextDispatchable").mockResolvedValue(undefined);
	try {
		await press(tree, "Drop them");
		await press(tree, "Send answer");
		expect((await held(ref)).outbox).toHaveLength(1);
		expect(docks(tree)).toBe(0);
		await takeBack(ref, "cancel");
		expect(docks(tree)).toBe(1);
	} finally {
		gate.mockRestore();
	}
	await press(tree, "Send answer");
	await vi.waitFor(() => expect(hub.mutations()).toEqual(["turn/start"]));
	expect(docks(tree)).toBe(0);
});

it("answers with the taken-back text after Edit, from the composer under the question", async () => {
	const ref = "ref-answer-edited";
	const { tree, hub, route } = await answerOffline(ref);
	await takeBack(ref, "edit");
	expect(docks(tree)).toBe(1);
	const text = field(tree)?.props.value;
	expect(text).toContain("Drop them");

	await reach(tree, route, true);
	expect(docks(tree)).toBe(1);
	expect(field(tree)?.props.value).toBe(text);
	await press(tree, "Send your answer");
	await vi.waitFor(() => expect(hub.mutations()).toHaveLength(1));
	await settle();
	expect(docks(tree)).toBe(0);
	expect(field(tree)?.props.value).toBe("");
	expect(await held(ref)).toMatchObject({ outbox: [], recovery: [] });
	expect(hub.mutations()).toHaveLength(1);
});

it("offers the question again when an answer a Stop held is dropped, not while it is held", async () => {
	const ref = "ref-answer-held";
	const { tree } = await answerOffline(ref);
	await act(async () => {
		getNativeMutationRuntime().cancelUnattempted(key(ref));
	});
	await settle();
	expect(ghostStates(tree)).toEqual(["held"]);
	expect(docks(tree)).toBe(0);
	await takeBack(ref, "cancel");
	expect(docks(tree)).toBe(1);
});

it("keeps an answer that may have gone out as the answer, and Send off while the question still shows", async () => {
	const ref = "ref-answer-uncertain";
	const { tree, hub, route, id } = await answerOffline(ref);
	const { storage } = getNativeMutationRuntime();
	await storage.markAttempted(id);
	await storage.markUnknown(id, "blockedUnknown", { onlyAttempted: true });
	await act(async () => {
		await getNativeMutationRuntime().discardRecovery("no-such-row", key(ref));
	});
	await settle();
	expect(ghostStates(tree)).toEqual(["unconfirmed"]);
	await press(tree, "Discard");
	expect((await held(ref)).outbox).toEqual([]);
	expect(docks(tree)).toBe(0);

	await reach(tree, route, true);
	expect(docks(tree)).toBe(0);
	await type(tree, "another message");
	expect(sendDisabled(tree, "Send")).toBe(true);
	expect(hub.mutations()).toEqual([]);
});

/** The hub refuses the next message for good. `meanwhile` runs before it answers. */
function refuseNext(
	hub: Awaited<ReturnType<typeof mount>>["hub"],
	cause?: string,
	meanwhile?: (id: string) => Promise<unknown>,
) {
	const answer = hub.client.request.bind(hub.client) as (method: string, params: unknown) => Promise<unknown>;
	const sent: string[] = [];
	vi.spyOn(hub.client, "request").mockImplementation((async (method: string, params: { clientMutationId: string }) => {
		if (method !== "turn/start") return answer(method, params);
		sent.push(params.clientMutationId);
		if (sent.length > 1) return answer(method, params);
		await meanwhile?.(params.clientMutationId);
		throw new WireError("refused", -32011, {
			evenerErrorInfo: "conflict",
			clientMutationId: params.clientMutationId,
			mutationOutcome: "notAccepted",
			retryDisposition: "none",
			...(cause === undefined ? {} : { cause }),
		});
	}) as never);
	return sent;
}

async function refusedOnce(ref: string) {
	await act(async () => {
		await vi.waitFor(async () => expect((await held(ref)).recovery).toHaveLength(1));
	});
}

it.each([undefined, "journaledRejection"])(
	"offers the question again when the hub refuses its answer for good (cause %s), and sends each answer once",
	async (cause) => {
		const ref = `ref-answer-refused-${cause}`;
		const { tree, hub } = await mount(thread(ref, "awaiting", true));
		const sent = refuseNext(hub, cause);
		await press(tree, "Drop them");
		await press(tree, "Send answer");
		await refusedOnce(ref);
		await settle();
		expect(ghostStates(tree)).toEqual(["refused"]);
		expect(docks(tree)).toBe(1);
		expect(sendDisabled(tree, "Send answer")).toBeFalsy();

		await press(tree, "Send answer");
		await act(async () => {
			await vi.waitFor(() => expect(sent).toHaveLength(2));
		});
		await settle();
		expect(docks(tree)).toBe(0);
		expect(new Set(sent).size).toBe(2);
		expect((await held(ref)).recovery.map((row) => row.clientMutationId)).toEqual([sent[0]]);
	},
);

it("keeps a refused answer as the answer while another attempt of it may have landed", async () => {
	const ref = "ref-answer-refused-uncertain";
	const { tree, hub } = await mount(thread(ref, "awaiting", true));
	refuseNext(hub, undefined, (id) => getNativeMutationRuntime().storage.markAttempted(id));
	await press(tree, "Drop them");
	await press(tree, "Send answer");
	await refusedOnce(ref);
	await settle();
	expect(docks(tree)).toBe(0);
});

it("does not offer a refused answer's question once the session no longer waits for it", async () => {
	const ref = "ref-answer-refused-elsewhere";
	const served = thread(ref, "awaiting", true);
	const { tree, hub } = await mount(served);
	// Somebody answers on another device while this answer is out.
	refuseNext(hub, undefined, async () => {
		Object.assign(served.evener as object, { askPending: false });
		hub.notify({
			method: "thread/status/changed",
			params: { threadId: served.id, ref, status: { type: "idle" }, askPending: false },
		} as never);
	});
	await press(tree, "Drop them");
	await press(tree, "Send answer");
	await refusedOnce(ref);
	await settle();
	expect(docks(tree)).toBe(0);
});
