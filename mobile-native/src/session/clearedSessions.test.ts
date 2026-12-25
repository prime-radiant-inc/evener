// A Clear keeps the session's ref and replaces the thread behind it. These
// cases run the app's own session entry, store, conversation service and
// durable runtime against a hub that serves the replacement.
import "../conversationPlatform.testkit";
import { type Thread, type ThreadClearResponse, WireError } from "@evener/appwire-client";
import { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { NativeMutationRuntime, nativeMutationTargetKey } from "../nativeMutationRuntime";
import { openSqliteSyncDouble, type SqliteDoubleDatabase } from "../sqliteSync.testkit";
import { NativeConversationSessions } from "./nativeConversationSessions";

const HUB = "hub-1";
const REF = "local:workspace";
const KEY = nativeMutationTargetKey(HUB, REF);
const BEFORE = "thread-before";
const AFTER = "thread-after";

function thread(id: string, name: string): Thread {
	return {
		id,
		sessionId: id,
		name,
		preview: "",
		ephemeral: false,
		modelProvider: "anthropic",
		createdAt: 0,
		updatedAt: 0,
		status: { type: "idle" },
		cwd: "",
		cliVersion: "",
		source: "",
		turns: [],
		evener: {
			ref: REF,
			instanceId: id,
			mutationStateAuthoritative: true,
			capabilities: {
				send: true,
				steer: true,
				interrupt: true,
				queue: true,
				compact: false,
				clear: true,
				forkFromTurn: false,
				shutdown: false,
				changeModel: false,
				changeVisionModel: false,
				sharedNotes: false,
				goal: false,
				rename: false,
			},
			queue: { revision: 0, depth: 0, preview: [] },
		},
	} as unknown as Thread;
}

/** A hub whose session another client can clear. Its daemon runs a message
 * only for the instance the message names. */
function clearableHub() {
	const client = new FakeClient("ready");
	const hub = { client, serving: thread(BEFORE, "Before"), ran: [] as string[] };
	client.on("thread/read", () => ({ thread: hub.serving }));
	client.on("turn/start", (params) => {
		if (params.expectedInstanceId !== hub.serving.id)
			throw new WireError("refused", -32013, {
				evenerErrorInfo: "conflict",
				clientMutationId: params.clientMutationId,
				mutationOutcome: "notAccepted",
				retryDisposition: "none",
			});
		hub.ran.push(params.expectedInstanceId);
		return {
			receipt: {
				clientMutationId: params.clientMutationId,
				disposition: "applied",
				threadId: hub.serving.id,
				turnId: "turn-1",
				projectionState: "pending",
			},
			turn: { id: "turn-1" },
		} as never;
	});
	return hub;
}

const send = (threadId: string) =>
	runtime.submit({
		kind: "send",
		hubId: HUB,
		targetRef: REF,
		threadId,
		instanceId: threadId,
		input: [{ type: "text", text: "hello" }],
	});

const callsOf = (client: FakeClient, method: string) => client.calls.filter((call) => call.method === method).length;

let database: SqliteDoubleDatabase;
let runtime: NativeMutationRuntime;
let sessions: NativeConversationSessions;

beforeEach(() => {
	const opened = openSqliteSyncDouble();
	database = opened.database;
	let id = 0;
	runtime = new NativeMutationRuntime(opened.port, { createMutationId: () => `mutation-${++id}` });
	sessions = new NativeConversationSessions({ runtime: () => runtime, flushOutbox: () => {} });
});

afterEach(async () => {
	vi.useRealTimers();
	vi.restoreAllMocks();
	sessions.dispose();
	await runtime.stop();
	database.close();
});

async function openSession(hub: ReturnType<typeof clearableHub>) {
	sessions.setConnection(HUB, hub.client);
	const { entry } = sessions.attach(HUB, REF);
	await vi.waitFor(() => expect(entry.store.getState().latestReadState).toBe("ready"));
	return entry;
}

it("sends to the replacement after the read that found another client's Clear", async () => {
	const hub = clearableHub();
	const { store } = await openSession(hub);

	hub.serving = thread(AFTER, "After");
	await store.getState().ensureLatest();
	expect(store.getState().conversation?.threadId).toBe(AFTER);

	await send(AFTER);
	await vi.waitFor(() => expect(hub.ran).toEqual([AFTER]));
});

it("never runs a message written before the Clear in the replacement", async () => {
	const hub = clearableHub();
	const { store } = await openSession(hub);

	hub.serving = thread(AFTER, "After");
	await store.getState().ensureLatest();
	await send(BEFORE);
	await vi.waitFor(async () =>
		expect((await runtime.read(KEY)).recovery).toEqual([
			expect.objectContaining({ clientMutationId: "mutation-1", recoveryKind: "rejected" }),
		]),
	);
	expect(hub.ran).toEqual([]);

	await send(AFTER);
	await vi.waitFor(() => expect(hub.ran).toEqual([AFTER]));
});

it("opens the gate again after the phone's storage failed under a good read", async () => {
	vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
	vi.spyOn(console, "error").mockImplementation(() => {});
	const hub = clearableHub();
	const { store } = await openSession(hub);

	const restore = vi.spyOn(runtime.storage, "restoreProvenAbsent").mockRejectedValueOnce(new Error("disk I/O error"));
	await store.getState().ensureLatest();
	expect(restore).toHaveBeenCalledTimes(1);
	expect(store.getState().latestReadState).toBe("ready");

	await send(BEFORE);
	await vi.advanceTimersByTimeAsync(1_000);
	await vi.waitFor(() => expect(hub.ran).toEqual([BEFORE]));
});

it("reads the replacement after this client's own Clear overtakes a read", async () => {
	const hub = clearableHub();
	const { store, service } = await openSession(hub);
	if (!service) throw new Error("the session has no service");

	// The replacement's announcement starts a read, and the Clear's own answer,
	// which names no saved title, lands before that read does.
	hub.serving = thread(AFTER, "After");
	let release = () => {};
	const held = new Promise<void>((resolve) => {
		release = resolve;
	});
	hub.client.on("thread/read", async () => {
		await held;
		return { thread: hub.serving };
	});
	const before = callsOf(hub.client, "thread/read");
	void store.getState().ensureLatest();
	await vi.waitFor(() => expect(callsOf(hub.client, "thread/read")).toBe(before + 1));
	const cleared = service.adoptClear({ ref: REF, thread: thread(AFTER, "") } as unknown as ThreadClearResponse);
	void store.getState().openProjected(service, REF, cleared);
	release();

	await vi.waitFor(() => expect(store.getState().conversation?.name).toBe("After"));
	await send(AFTER);
	await vi.waitFor(() => expect(hub.ran).toEqual([AFTER]));
});
