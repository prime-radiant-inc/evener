import {
	ConversationScreenProps,
	QUESTION_TURN,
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
import { type Thread, WireError } from "@evener/appwire-client";
import { act, type ReactTestRenderer } from "react-test-renderer";
import { beforeEach, expect, it, vi } from "vitest";
import { nativePlatform } from "./conversationPlatform.testkit";
import { getNativeMutationRuntime, nativeMutationTargetKey } from "./nativeMutationRuntime";
import { dropped as droppedConnection, pressable, renderedText, settle } from "./renderNative.testkit";
import { queueHosts } from "./QueueSheet";
import { sheetKey } from "./sheet/sheetHosts";
import { isComposedAnswer } from "./questionAnswers";
import { QuestionDock } from "./session/QuestionDock";
import { askReplyTurn, ghostStates, press } from "./conversationScreenTestUtils";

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

/** Presses `choices` offline, the last of which sends; the answer waits in the
 * outbox. */
async function answerOffline(
	ref: string,
	served = thread(ref, "awaiting", true),
	choices = ["Drop them", SEND_OFFLINE],
) {
	const mounted = await mount(served);
	await reach(mounted.tree, mounted.route, false);
	for (const choice of choices) await press(mounted.tree, choice);
	const { outbox } = await held(ref);
	expect(outbox).toHaveLength(1);
	expect(docks(mounted.tree)).toBe(0);
	return { ...mounted, id: outbox[0].clientMutationId };
}

/** A session that waits for the answers to two questions, asked at once. */
function askedTwice(ref: string): Thread {
	const [ask] = QUESTION_TURN.items;
	const { questions } = JSON.parse(ask.argumentsJson);
	const release = { header: "Release", question: "When?", options: [{ label: "Tonight", detail: "" }] };
	const argumentsJson = JSON.stringify({ questions: [...questions, { ...release, multi_select: false }] });
	return {
		...thread(ref, "awaiting", true),
		turns: [{ ...QUESTION_TURN, items: [{ ...ask, argumentsJson }] }],
	} as unknown as Thread;
}
const ANSWER_BOTH = ["Drop them", "Tonight"];
const sentTexts = (hub: Awaited<ReturnType<typeof mount>>["hub"]) =>
	hub.requests
		.filter((request) => request.method === "turn/start")
		.map((request) => (request.params.input as { text: string }[]).map((item) => item.text).join("\n"));

// First in this file: the screens of one file share one runtime, and only its
// first acquisition opens the database.
it("opens while the message database cannot, and hears of a taken-back answer once Retry opened it", async () => {
	const ref = "ref-answer-no-database";
	const database = "evener-mutations.db";
	nativePlatform.sqlitePorts.set(database, {
		execSync: () => {
			throw new Error("database or disk is full");
		},
	});
	const asked = thread(ref, "awaiting", true);
	const turns = [askReplyTurn("t0", "EARLIER_ASK", "EARLIER_REPLY"), ...(asked.turns ?? [])];
	const { tree, route } = await mount({ ...asked, turns } as unknown as Thread).finally(() =>
		nativePlatform.sqlitePorts.delete(database),
	);
	expect(renderedText(tree)).toContain("EARLIER_REPLY");
	expect(docks(tree)).toBe(1);

	await press(tree, "Retry");
	expect(pressable(tree, "Retry")).toBeUndefined();
	await reach(tree, route, false);
	await press(tree, "Drop them");
	await press(tree, SEND_OFFLINE);
	expect(docks(tree)).toBe(0);
	const [waiting] = (await held(ref)).outbox;
	await act(async () => {
		expect(await getNativeMutationRuntime().removeQueuedMessage(waiting.clientMutationId, key(ref))).toBe(true);
	});
	expect(docks(tree)).toBe(1);
});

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

it.each([
	["as it is", (text: string) => text],
	["without its first line", (text: string) => text.slice(text.indexOf("\n") + 1)],
])("sends an edited answer to several questions, %s, as the whole reply", async (name, kept) => {
	const ref = `ref-answers-edited-${name}`;
	const { tree, hub, route } = await answerOffline(ref, askedTwice(ref), [
		...ANSWER_BOTH,
		"Send answers when you're back online",
	]);
	await takeBack(ref, "edit");
	const edited = kept(String(field(tree)?.props.value)).replace("Tonight", "Tomorrow");
	expect(edited).toContain("Tomorrow");
	await type(tree, edited);

	await reach(tree, route, true);
	await press(tree, "Send your answer");
	await vi.waitFor(() => expect(hub.mutations()).toHaveLength(1));
	await settle();
	expect(sentTexts(hub)).toEqual([edited]);
	expect(docks(tree)).toBe(0);
	expect(field(tree)?.props.value).toBe("");
	expect(await held(ref)).toMatchObject({ outbox: [], recovery: [] });
});

it("answers only the question in front with text typed under the dock after a taken-back answer", async () => {
	const ref = "ref-answers-typed-anew";
	const { tree, hub, route } = await answerOffline(ref, askedTwice(ref), [
		...ANSWER_BOTH,
		"Send answers when you're back online",
	]);
	await takeBack(ref, "edit");
	await type(tree, "");
	await type(tree, "FRESH_TEXT");
	await reach(tree, route, true);
	await press(tree, "Send your answer");
	await vi.waitFor(() => expect(hub.mutations()).toHaveLength(1));
	const [sent] = sentTexts(hub);
	expect(sent).toContain("Drop them");
	expect(sent).toContain("FRESH_TEXT");
	expect(sent).not.toContain("Tonight");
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

it.each([
	["one question", (ref: string) => thread(ref, "awaiting", true), ["Drop them", "Send answer"]],
	["several questions", askedTwice, [...ANSWER_BOTH, "Send answers"]],
])("sends a refused answer to %s, edited, as the whole reply", async (name, asked, choices) => {
	const ref = `ref-answers-refused-edited-${name}`;
	const { tree, hub } = await mount(asked(ref));
	const sent = refuseNext(hub);
	for (const choice of choices) await press(tree, choice);
	await refusedOnce(ref);
	await settle();
	await press(tree, "Edit");
	await press(tree, "Other answer…");
	const edited = String(field(tree)?.props.value).replace(choices[choices.length - 2], "Tomorrow");
	expect(edited).toContain("Tomorrow");
	await type(tree, edited);
	await press(tree, "Send your answer");
	await act(async () => {
		await vi.waitFor(() => expect(sent).toHaveLength(2));
	});
	await settle();
	expect(sentTexts(hub)).toEqual([edited]);
	expect(docks(tree)).toBe(0);
});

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

it("gives a refused answer back as an ordinary message once the session no longer waits for it", async () => {
	const ref = "ref-answer-refused-elsewhere";
	const served = thread(ref, "awaiting", true);
	const { tree, hub } = await mount(served);
	// Somebody answers on another device while this answer is out.
	const sent = refuseNext(hub, undefined, async () => {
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

	await press(tree, "Edit");
	const text = String(field(tree)?.props.value);
	expect(text).toContain("Drop them");
	expect(isComposedAnswer(text)).toBe(false);
	await press(tree, "Send");
	await act(async () => {
		await vi.waitFor(() => expect(sent).toHaveLength(2));
	});
	expect(sentTexts(hub)).toEqual([text]);
});
