import { afterEach, expect, test, vi } from "vitest";
import { WireError } from "@evener/appwire-client";
import { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import {
	MutationOutbox,
	createMutationProjectionFence,
	type MutationAttachmentRef,
	type MutationLifecycleTarget,
	type MutationOutboxChannel,
	type MutationPersistencePort,
	type MutationPersistenceSnapshot,
} from "@evener/appwire-client/state/mutation";
import type { ThreadReadResponse } from "@evener/appwire-client";
import type { SqliteSync } from "./sqliteSync";
import { openSqliteSyncDouble, type SqliteDoubleDatabase } from "./sqliteSync.testkit";
import { MutationOutboxSQLite } from "./mutationOutboxStorage";
import {
	getNativeMutationRuntime,
	nativeMutationTargetKey,
	NativeMutationRuntime,
	type NativeMutationRequest,
} from "./nativeMutationRuntime";
import { MutationNotSentError } from "./conversation/state/conversationMutation";
import { projectNativeMutationRecovery } from "./MutationRecoveryPanel";
import { ghosts } from "./session/ghosts";

const expoSQLite = vi.hoisted(() => ({ openDatabaseSync: vi.fn() }));
vi.mock("expo-sqlite", () => expoSQLite);
vi.mock("react-native", async () => (await import("./renderNative.testkit")).nativeModuleMock());
let database: SqliteDoubleDatabase | undefined;

function openDatabase(): SqliteSync {
	const opened = openSqliteSyncDouble();
	database = opened.database;
	return opened.port;
}

afterEach(() => {
	database?.close();
	database = undefined;
	expoSQLite.openDatabaseSync.mockReset();
});

function request(kind: Exclude<NativeMutationRequest["kind"], "promote">): NativeMutationRequest {
	return {
		hubId: "hub-1",
		targetRef: "ref-1",
		threadId: "thread-1",
		instanceId: "instance-1",
		kind,
		input: [{ type: "text", text: "hello" }],
	};
}

function appliedReceipt(params: unknown): never {
	const { clientMutationId } = params as { clientMutationId: string };
	return {
		receipt: {
			clientMutationId,
			disposition: "applied",
			threadId: "thread-1",
			turnId: "turn-1",
			projectionState: "pending",
		},
		turn: { id: "turn-1" },
	} as never;
}

function readResponse(
	targetRef: string,
	options: {
		authoritative?: boolean;
		ids?: string[];
		resumeRequired?: boolean;
		status?: string;
		threadId?: string;
	} = {},
): ThreadReadResponse {
	return {
		thread: {
			id: options.threadId ?? "thread-1",
			status: { type: options.status ?? "ready" },
			evener: {
				ref: targetRef,
				capabilities: {},
				queue: { clientMutationIds: options.ids ?? [] },
				mutationStateAuthoritative: options.authoritative ?? true,
				resumeRequired: options.resumeRequired,
			},
		},
	} as ThreadReadResponse;
}

function registerAndStart(runtime: NativeMutationRuntime, client: FakeClient, hubId = "hub-1", targetRef = "ref-1") {
	runtime.registerTarget(hubId, targetRef, client);
	return runtime.start();
}

// The startup/retry regressions share a real NativeMutationRuntime with an
// injected timer port that records the armed callbacks and cleared ids and can
// throw on chosen setup attempts; no real timer is ever created.
function timerRecordingRuntime(failSetups?: (attempt: number) => boolean) {
	const intervals: Array<() => void> = [];
	const cleared: number[] = [];
	let attempts = 0;
	const runtime = new NativeMutationRuntime(openDatabase(), {
		createMutationId: () => "mutation-1",
		setInterval: (callback) => {
			attempts += 1;
			if (failSetups?.(attempts)) throw new Error("timer setup unavailable");
			intervals.push(callback);
			return intervals.length;
		},
		clearInterval: (intervalId) => cleared.push(intervalId),
	});
	return { runtime, intervals, cleared, attempts: () => attempts };
}

test("a target stays gated until a matching authoritative read opens it", async () => {
	const runtime = new NativeMutationRuntime(openDatabase(), {
		createMutationId: () => "mutation-1",
	});
	const client = new FakeClient("ready");
	client.on("turn/start", appliedReceipt);
	await registerAndStart(runtime, client);

	await runtime.submit(request("send"));
	expect(client.calls).toHaveLength(0);

	const lease = runtime.beginAuthoritativeRead("hub-1", "ref-1", client);
	expect(lease).toBeDefined();
	await runtime.reconcileAuthoritativeRead(lease!, readResponse("ref-1"));

	await vi.waitFor(() => expect(client.calls).toHaveLength(1));
	await runtime.stop();
});

test("submit returns the durable row's id as a local admission after an ordinary enqueue", async () => {
	const runtime = new NativeMutationRuntime(openDatabase(), {
		createMutationId: () => "mutation-1",
	});
	const client = new FakeClient("ready");
	await registerAndStart(runtime, client);

	const admission = await runtime.submit(request("send"));

	const [row] = (await runtime.read(nativeMutationTargetKey("hub-1", "ref-1"))).outbox;
	expect(row).toMatchObject({ clientMutationId: "mutation-1" });
	expect(admission).toEqual({ clientMutationId: "mutation-1" });
	// The production path acknowledges at the enqueue boundary, before the
	// daemon answers, so the local admission carries no wire receipt.
	expect(admission).not.toHaveProperty("receipt");
	await runtime.stop();
});

test("submit returns the interrupt row's id as a local admission after a Stop", async () => {
	let nextId = 0;
	const runtime = new NativeMutationRuntime(openDatabase(), {
		createMutationId: () => `mutation-${++nextId}`,
	});
	const client = new FakeClient("connecting");
	runtime.registerTarget("hub-1", "ref-1", client);
	await runtime.start();

	await runtime.submit(request("send"));
	const admission = await runtime.submit(request("interrupt"));

	expect(await runtime.storage.getOutbox("mutation-2")).toMatchObject({
		clientMutationId: "mutation-2",
		method: "turn/interrupt",
	});
	expect(admission).toEqual({ clientMutationId: "mutation-2" });
	await runtime.stop();
});

test("submit returns the resend row's id as a local admission after a recovery resend", async () => {
	let nextId = 0;
	const runtime = new NativeMutationRuntime(openDatabase(), {
		createMutationId: () => `mutation-${++nextId}`,
	});
	await runtime.start();
	await runtime.submit(request("send"));
	expect(await runtime.storage.transferToRecovery("mutation-1", "editing")).toBeDefined();

	const admission = await runtime.submit({ ...request("send"), recoverySourceIds: ["mutation-1"] });

	const rows = (await runtime.read(nativeMutationTargetKey("hub-1", "ref-1"))).outbox;
	expect(rows.map((row) => row.clientMutationId)).toEqual(["mutation-2"]);
	expect(admission).toEqual({ clientMutationId: "mutation-2" });
	await runtime.stop();
});

test("read and storage subscriptions expose a scoped rejection without changing origin identity", async () => {
	let nextId = 0;
	const runtime = new NativeMutationRuntime(openDatabase(), {
		createMutationId: () => `mutation-${++nextId}`,
		getOwnClientId: () => "origin-a",
	});
	const client = new FakeClient("ready");
	client.on("turn/start", (params) => {
		const { clientMutationId } = params as { clientMutationId: string };
		throw new WireError("turn is not active", -32000, {
			clientMutationId,
			mutationOutcome: "notAccepted",
		});
	});
	runtime.registerTarget("hub-a", "ref-1", client);
	await runtime.start();
	const targetKey = nativeMutationTargetKey("hub-a", "ref-1");
	const changes: string[][] = [];
	const unsubscribe = runtime.subscribeStorage((targetRefs) => {
		changes.push([...targetRefs]);
	});

	await runtime.submit({ ...request("send"), hubId: "hub-a" });
	expect(changes).toEqual([[targetKey]]);
	const lease = runtime.beginAuthoritativeRead("hub-a", "ref-1", client);
	await runtime.reconcileAuthoritativeRead(lease!, readResponse("ref-1"));
	await vi.waitFor(async () => {
		expect(await runtime.storage.getRecovery("mutation-1")).toMatchObject({
			targetRef: targetKey,
			originClientId: "origin-a",
			recoveryKind: "rejected",
		});
	});

	const snapshot = await runtime.read(targetKey);
	expect(snapshot.outbox).toEqual([]);
	expect(snapshot.optimistic).toEqual([]);
	expect(snapshot.recovery).toMatchObject([{ clientMutationId: "mutation-1", targetRef: targetKey }]);
	expect(changes).toEqual([[targetKey], [targetKey]]);

	const changeCount = changes.length;
	unsubscribe();
	await runtime.submit({ ...request("send"), hubId: "hub-a" });
	expect(changes).toHaveLength(changeCount);
	await runtime.stop();
});

test("discardRecovery notifies storage listeners after the durable deletion completes", async () => {
	let nextId = 0;
	const runtime = new NativeMutationRuntime(openDatabase(), {
		createMutationId: () => `mutation-${++nextId}`,
		getOwnClientId: () => "origin-a",
	});
	const client = new FakeClient("ready");
	client.on("turn/start", (params) => {
		const { clientMutationId } = params as { clientMutationId: string };
		throw new WireError("turn is not active", -32000, {
			clientMutationId,
			mutationOutcome: "notAccepted",
		});
	});
	runtime.registerTarget("hub-a", "ref-1", client);
	await runtime.start();
	const targetKey = nativeMutationTargetKey("hub-a", "ref-1");
	const changes: string[][] = [];
	const unsubscribe = runtime.subscribeStorage((targetRefs) => changes.push([...targetRefs]));

	await runtime.submit({ ...request("send"), hubId: "hub-a" });
	const lease = runtime.beginAuthoritativeRead("hub-a", "ref-1", client);
	await runtime.reconcileAuthoritativeRead(lease!, readResponse("ref-1"));
	await vi.waitFor(async () => {
		expect(await runtime.storage.getRecovery("mutation-1")).toMatchObject({
			targetRef: targetKey,
			recoveryKind: "rejected",
		});
	});
	expect(changes).toEqual([[targetKey], [targetKey]]);
	// A second listener probes the durable state at notify time, so the
	// test can pin that it ran after the storage write: a notify that
	// raced ahead of the DELETE would still observe the row here.
	let readAtNotify: ReturnType<typeof runtime.read> | undefined;
	const unsubscribeProbe = runtime.subscribeStorage(() => {
		readAtNotify = runtime.read(targetKey);
	});

	const discarded = await runtime.discardRecovery("mutation-1", targetKey);
	expect(discarded).toBe(true);
	expect(changes).toEqual([[targetKey], [targetKey], [targetKey]]);
	expect(await runtime.storage.getRecovery("mutation-1")).toBeUndefined();
	expect(readAtNotify).toBeDefined();
	expect((await readAtNotify)?.recovery).toEqual([]);
	unsubscribe();
	unsubscribeProbe();
	await runtime.stop();
});

test("a discard that removes nothing still notifies the storage projection", async () => {
	const runtime = new NativeMutationRuntime(openDatabase(), {
		createMutationId: () => "mutation-1",
	});
	const targetKey = nativeMutationTargetKey("hub-a", "ref-1");
	const changes: string[][] = [];
	const unsubscribe = runtime.subscribeStorage((targetRefs) => changes.push([...targetRefs]));

	// The zero-included rule (docs/design/stop-cancellation-outbox.md §4):
	// the notify follows the write's completion, not its rows-affected
	// count, so a discard whose DELETE commits over zero rows - the row was
	// already removed, or belongs to another target - still refreshes the
	// projection instead of waiting for an unrelated mutation event.
	const discarded = await runtime.discardRecovery("mutation-404", targetKey);
	expect(discarded).toBe(false);
	expect(changes).toEqual([[targetKey]]);
	unsubscribe();
});

test("a failed discard write stays silent and reports the failure", async () => {
	const database = openDatabase();
	const originalRunSync = database.runSync;
	database.runSync = (sql, ...params) => {
		if (sql.includes("DELETE FROM mutation_recovery")) throw new Error("journal unavailable");
		return originalRunSync(sql, ...params);
	};
	const runtime = new NativeMutationRuntime(database, {
		createMutationId: () => "mutation-1",
	});
	const targetKey = nativeMutationTargetKey("hub-a", "ref-1");
	const changes: string[][] = [];
	const unsubscribe = runtime.subscribeStorage((targetRefs) => changes.push([...targetRefs]));

	// The other half of the zero-included rule: the notify follows a
	// completed write, so a failed one stays silent (§6: a failed discard
	// leaves the rows for the next attempt) and the error propagates.
	await expect(runtime.discardRecovery("mutation-1", targetKey)).rejects.toThrow("journal unavailable");
	expect(changes).toEqual([]);
	unsubscribe();
});

test("the runtime feeds the shared projection fence through its scoped read contract", async () => {
	let nextId = 0;
	const runtime = new NativeMutationRuntime(openDatabase(), {
		createMutationId: () => `mutation-${++nextId}`,
	});
	await runtime.submit(request("queue"));

	const targetKey = nativeMutationTargetKey("hub-1", "ref-1");
	// Compile-level conformance with no adapter: the scoped read returns
	// the package's own MutationPersistenceSnapshot, so a field added to
	// the shared snapshot breaks here instead of silently diverging in a
	// parallel native copy - and a read that takes the target key as
	// required still satisfies the fence's MutationPersistencePort
	// parameter structurally, because a required-arg method widens to the
	// port's optional-arg method shape.
	const fence = createMutationProjectionFence<MutationAttachmentRef>();
	const refresh = await fence.refresh(runtime, targetKey);
	if (!refresh) throw new Error("the scoped refresh must produce a snapshot");
	expect([...refresh.apply()]).toEqual([targetKey]);
	expect(refresh.snapshot.outbox).toMatchObject([{ clientMutationId: "mutation-1", targetRef: targetKey }]);
	expect(refresh.snapshot.optimistic).toEqual([]);
	expect(refresh.snapshot.recovery).toEqual([]);

	// The contract's own compile-level pin: the native read takes the
	// composite target key as REQUIRED, so the all-targets form the shared
	// port permits is not callable on the runtime's own type. The binding
	// is type-level only and never executes.
	// @ts-expect-error the native read contract requires the composite target key
	const readWithoutTarget: () => Promise<MutationPersistenceSnapshot<MutationAttachmentRef>> = runtime.read;
	expect(readWithoutTarget).toBe(runtime.read);

	// The one route that remains to the all-targets form is the structural
	// widening the port's method shape permits. The native recovery
	// projection is scoped (the storage's listRecovery requires the exact
	// composite key), so that form has no native backing: the widened
	// reference fails loudly rather than returning a snapshot that
	// silently drops recovery rows, and the fence degrades the rejected
	// read to a no-op refresh.
	const widened: MutationPersistencePort<MutationAttachmentRef> = runtime;
	await expect(widened.read()).rejects.toThrow(/targetRef is required/);
	expect(await fence.refresh(widened)).toBe(false);
});

test("an attempted non-authoritative read notifies the storage projection after blocking a record", async () => {
	const runtime = new NativeMutationRuntime(openDatabase(), {
		createMutationId: () => "mutation-1",
	});
	const client = new FakeClient("ready");
	runtime.registerTarget("hub-1", "ref-1", client);
	await runtime.start();
	const targetKey = nativeMutationTargetKey("hub-1", "ref-1");
	const changes: string[][] = [];
	const unsubscribe = runtime.subscribeStorage((targetRefs) => changes.push([...targetRefs]));
	await runtime.submit(request("send"));
	await runtime.storage.markAttempted("mutation-1");
	const lease = runtime.beginAuthoritativeRead("hub-1", "ref-1", client);

	await expect(
		runtime.reconcileAuthoritativeRead(lease!, readResponse("ref-1", { authoritative: false })),
	).resolves.toBe("reconciled");
	expect(changes).toEqual([[targetKey], [targetKey]]);
	expect(await runtime.storage.getOutbox("mutation-1")).toMatchObject({ state: "blockedUnknown" });
	unsubscribe();
	await runtime.stop();
});

test("a stale lease still notifies after its non-authoritative blocking write commits", async () => {
	const runtime = new NativeMutationRuntime(openDatabase(), {
		createMutationId: () => "mutation-1",
	});
	const client = new FakeClient("ready");
	const replacement = new FakeClient("ready");
	runtime.registerTarget("hub-1", "ref-1", client);
	await runtime.start();
	const targetKey = nativeMutationTargetKey("hub-1", "ref-1");
	const changes: string[][] = [];
	const unsubscribe = runtime.subscribeStorage((targetRefs) => changes.push([...targetRefs]));
	await runtime.submit(request("send"));
	await runtime.storage.markAttempted("mutation-1");
	const markUnknown = runtime.storage.markUnknown.bind(runtime.storage);
	runtime.storage.markUnknown = async (clientMutationId, state, options) => {
		const changed = await markUnknown(clientMutationId, state, options);
		runtime.registerTarget("hub-1", "ref-1", replacement);
		return changed;
	};
	const lease = runtime.beginAuthoritativeRead("hub-1", "ref-1", client);

	await expect(
		runtime.reconcileAuthoritativeRead(lease!, readResponse("ref-1", { authoritative: false })),
	).resolves.toBe("stale");
	expect(changes).toEqual([[targetKey], [targetKey]]);
	expect(await runtime.storage.getOutbox("mutation-1")).toMatchObject({ state: "blockedUnknown" });
	unsubscribe();
	await runtime.stop();
});

test.each([
	["non-authoritative", { authoritative: false }],
	["not-loaded", { status: "notLoaded" }],
] as const)("never-attempted work remains dispatchable after a %s read", async (_name, options) => {
	const runtime = new NativeMutationRuntime(openDatabase(), {
		createMutationId: () => "mutation-1",
	});
	const client = new FakeClient("ready");
	client.on("turn/start", appliedReceipt);
	await registerAndStart(runtime, client);
	await runtime.submit(request("send"));

	const lease = runtime.beginAuthoritativeRead("hub-1", "ref-1", client);
	await runtime.reconcileAuthoritativeRead(lease!, readResponse("ref-1", options));

	await vi.waitFor(() => expect(client.calls).toHaveLength(1));
	await runtime.stop();
});

// #4342: the hub's in-band backpressure refusal leaves the row queued with
// its refused attempt's evidence rolled back (the row's only unresolved
// attempt, so the marker clears), so the
// reconnect reconcile's onlyAttempted-guarded park skips it: the row
// survives a non-authoritative read still submitting and the ordinary flow
// redelivers it — on native exactly as on the browser.
test("a hub-refused row survives the non-authoritative reconcile and redelivers", async () => {
	const runtime = new NativeMutationRuntime(openDatabase(), {
		createMutationId: () => "mutation-1",
	});
	const client = new FakeClient("ready");
	let refuse = true;
	client.on("turn/start", (params) => {
		if (refuse) {
			throw new WireError("the hub's inbound queue is busy and did not accept this message", -32014, {
				evenerErrorInfo: "connectionBackpressure",
				clientMutationId: (params as { clientMutationId: string }).clientMutationId,
				mutationOutcome: "notAccepted",
				retryDisposition: "automatic",
				cause: "queueSaturated",
			});
		}
		return appliedReceipt(params);
	});
	await registerAndStart(runtime, client);
	await runtime.submit(request("send"));

	// The gate opens on an authoritative read; the hub refuses in band and
	// the row stays queued with its attempt evidence rolled back.
	const openingLease = runtime.beginAuthoritativeRead("hub-1", "ref-1", client);
	await runtime.reconcileAuthoritativeRead(openingLease!, readResponse("ref-1"));
	await vi.waitFor(() => expect(client.calls).toHaveLength(1));
	expect(await runtime.storage.getOutbox("mutation-1")).toMatchObject({ state: "submitting", attempted: false });

	// A non-authoritative reconnect read runs the onlyAttempted park over
	// submitting rows; the refused row's cleared marker keeps it out, and
	// the same flow redelivers it (refused again here — that is the
	// redelivery, not the park).
	const reconnectLease = runtime.beginAuthoritativeRead("hub-1", "ref-1", client);
	await runtime.reconcileAuthoritativeRead(reconnectLease!, readResponse("ref-1", { authoritative: false }));
	await vi.waitFor(() => expect(client.calls).toHaveLength(2));
	expect(await runtime.storage.getOutbox("mutation-1")).toMatchObject({ state: "submitting" });

	// Once the hub accepts, the ordinary read flow settles the row.
	refuse = false;
	const retryLease = runtime.beginAuthoritativeRead("hub-1", "ref-1", client);
	await runtime.reconcileAuthoritativeRead(retryLease!, readResponse("ref-1"));
	await vi.waitFor(() => expect(client.calls).toHaveLength(3));
	await vi.waitFor(async () => {
		expect(await runtime.storage.getOutbox("mutation-1")).toBeUndefined();
	});
	await runtime.stop();
});

// #4342 (review): a refusal rolls back only its OWN attempt's evidence. An
// earlier attempt whose response was lost leaves evidence behind, so the
// refused retry's rollback does not return the row to its never-attempted
// shape: the reconnect reconcile's onlyAttempted-guarded park keeps
// guarding the genuinely-uncertain row, and an authoritative read that
// proves absence reopens it for redelivery.
test("a refused retry after a lost response keeps the row's uncertain treatment", async () => {
	const runtime = new NativeMutationRuntime(openDatabase(), {
		createMutationId: () => "mutation-1",
	});
	const client = new FakeClient("ready");
	let outcome: "lost" | "refused" | "accepted" = "lost";
	client.on("turn/start", (params) => {
		if (outcome === "lost") {
			// A transport failure: no wire error data, the response never
			// arrives, the attempt stays unresolved.
			throw new Error("connection reset mid-request");
		}
		if (outcome === "refused") {
			throw new WireError("the hub's inbound queue is busy and did not accept this message", -32014, {
				evenerErrorInfo: "connectionBackpressure",
				clientMutationId: (params as { clientMutationId: string }).clientMutationId,
				mutationOutcome: "notAccepted",
				retryDisposition: "automatic",
				cause: "queueSaturated",
			});
		}
		return appliedReceipt(params);
	});
	await registerAndStart(runtime, client);
	await runtime.submit(request("send"));

	// Attempt 1's response is lost; the row keeps its evidence.
	const firstLease = runtime.beginAuthoritativeRead("hub-1", "ref-1", client);
	await runtime.reconcileAuthoritativeRead(firstLease!, readResponse("ref-1"));
	await vi.waitFor(() => expect(client.calls).toHaveLength(1));
	expect(await runtime.storage.getOutbox("mutation-1")).toMatchObject({
		state: "submitting",
		attempted: true,
		unresolvedAttempts: 1,
	});

	// Attempt 2 is refused in band; its rollback leaves the earlier
	// attempt's evidence in place.
	outcome = "refused";
	const secondLease = runtime.beginAuthoritativeRead("hub-1", "ref-1", client);
	await runtime.reconcileAuthoritativeRead(secondLease!, readResponse("ref-1"));
	await vi.waitFor(() => expect(client.calls).toHaveLength(2));
	expect(await runtime.storage.getOutbox("mutation-1")).toMatchObject({
		state: "submitting",
		attempted: true,
		unresolvedAttempts: 1,
	});

	// The genuinely-uncertain row parks on the non-authoritative reconnect
	// read instead of slipping past the onlyAttempted guard.
	const reconnectLease = runtime.beginAuthoritativeRead("hub-1", "ref-1", client);
	await runtime.reconcileAuthoritativeRead(reconnectLease!, readResponse("ref-1", { authoritative: false }));
	await vi.waitFor(async () => {
		expect(await runtime.storage.getOutbox("mutation-1")).toMatchObject({ state: "blockedUnknown" });
	});

	// An authoritative read proves absence, the row reopens, and the
	// ordinary flow redelivers it to acceptance.
	outcome = "accepted";
	const retryLease = runtime.beginAuthoritativeRead("hub-1", "ref-1", client);
	await runtime.reconcileAuthoritativeRead(retryLease!, readResponse("ref-1"));
	await vi.waitFor(() => expect(client.calls).toHaveLength(3));
	await vi.waitFor(async () => {
		expect(await runtime.storage.getOutbox("mutation-1")).toBeUndefined();
	});
	await runtime.stop();
});

type WireAnswer = "lost" | "busy" | "undecided" | "journaled" | "shape";

/** What the hub answers an attempt with, or a connection that loses it. */
function answerWith(answer: WireAnswer, params: unknown): never {
	if (answer === "lost") throw new Error("connection reset mid-request");
	if (answer === "shape") throw new WireError("invalid", -32602, { evenerErrorInfo: "invalidParams" });
	throw new WireError("refused", -32009, {
		evenerErrorInfo: "conflict",
		clientMutationId: (params as { clientMutationId: string }).clientMutationId,
		mutationOutcome: "notAccepted",
		retryDisposition: answer === "busy" ? "automatic" : "none",
		...(answer === "journaled" ? { cause: "journaledRejection" } : {}),
	});
}

/** Sends one message whose attempts get these answers, a read before each. */
async function sendAnswered(answers: readonly WireAnswer[]) {
	const runtime = new NativeMutationRuntime(openDatabase(), { createMutationId: () => "mutation-1" });
	const client = new FakeClient("ready");
	const left = [...answers];
	client.on("turn/start", (params) => answerWith(left.shift() as WireAnswer, params));
	await registerAndStart(runtime, client);
	await runtime.submit(request("send"));
	const read = async (options?: Parameters<typeof readResponse>[1]) => {
		const lease = runtime.beginAuthoritativeRead("hub-1", "ref-1", client);
		await runtime.reconcileAuthoritativeRead(lease!, readResponse("ref-1", options));
	};
	for (let sent = 1; sent <= answers.length; sent += 1) {
		await read();
		await vi.waitFor(() => expect(client.calls).toHaveLength(sent));
	}
	const targetKey = nativeMutationTargetKey("hub-1", "ref-1");
	const shown = async () =>
		ghosts(null, [], null, projectNativeMutationRecovery(targetKey, await runtime.read(targetKey)), true);
	await vi.waitFor(async () => expect(await shown()).toHaveLength(1));
	return { runtime, client, read, shown };
}

test.each<{ name: string; answers: WireAnswer[]; state: "unconfirmed" | "refused" }>([
	{ name: "a first attempt refused without the journal", answers: ["undecided"], state: "refused" },
	{ name: "a first attempt refused on its shape", answers: ["shape"], state: "refused" },
	{ name: "a refusal after one that never went in", answers: ["busy", "undecided"], state: "refused" },
	{ name: "a journaled refusal after a lost answer", answers: ["lost", "journaled"], state: "refused" },
	{ name: "a refusal without the journal after a lost answer", answers: ["lost", "undecided"], state: "unconfirmed" },
	{ name: "a refused shape after a lost answer", answers: ["lost", "shape"], state: "unconfirmed" },
	{ name: "a lost answer, a busy hub and a refusal", answers: ["lost", "busy", "undecided"], state: "unconfirmed" },
])("a refused message says it was not sent only when no attempt is open: $name", async ({ answers, state }) => {
	const { runtime, shown } = await sendAnswered(answers);
	const [ghost] = await shown();
	expect(ghost).toMatchObject(
		state === "refused"
			? { state, buttons: ["edit", "discard"], menu: [] }
			: { state, buttons: ["check", "discard"], menu: ["edit"] },
	);
	await runtime.stop();
});

test("an unconfirmed refusal stays through a read that does not name it and goes with one that does", async () => {
	const { runtime, client, read, shown } = await sendAnswered(["lost", "undecided"]);
	await read();
	expect((await shown())[0]?.state).toBe("unconfirmed");
	await read({ ids: ["mutation-1"] });
	expect(await shown()).toEqual([]);
	// Neither read sent the message again.
	expect(client.calls).toHaveLength(2);
	await runtime.stop();
});

test("a message parked while its only attempt is out and then refused was not sent", async () => {
	const runtime = new NativeMutationRuntime(openDatabase(), { createMutationId: () => "mutation-1" });
	const client = new FakeClient("ready");
	let refuse: () => void = () => undefined;
	client.on(
		"turn/start",
		(params) =>
			new Promise<never>((_, reject) => {
				refuse = () => {
					try {
						answerWith("undecided", params);
					} catch (error) {
						reject(error);
					}
				};
			}) as never,
	);
	await registerAndStart(runtime, client);
	await runtime.submit(request("send"));
	const targetKey = nativeMutationTargetKey("hub-1", "ref-1");
	const opening = runtime.beginAuthoritativeRead("hub-1", "ref-1", client);
	await runtime.reconcileAuthoritativeRead(opening!, readResponse("ref-1"));
	await vi.waitFor(() => expect(client.calls).toHaveLength(1));
	const parking = runtime.beginAuthoritativeRead("hub-1", "ref-1", client);
	await runtime.reconcileAuthoritativeRead(parking!, readResponse("ref-1", { authoritative: false }));
	expect(await runtime.storage.getOutbox("mutation-1")).toMatchObject({ state: "blockedUnknown" });
	refuse();
	await vi.waitFor(async () => {
		const rows = projectNativeMutationRecovery(targetKey, await runtime.read(targetKey));
		expect(ghosts(null, [], null, rows, true).map((ghost) => ghost.state)).toEqual(["refused"]);
	});
	await runtime.stop();
});

test("a non-authoritative read blocks attempted work without blocking later targets", async () => {
	const runtime = new NativeMutationRuntime(openDatabase(), {
		createMutationId: (() => {
			let next = 0;
			return () => `mutation-${++next}`;
		})(),
	});
	const firstClient = new FakeClient("ready");
	const secondClient = new FakeClient("ready");
	firstClient.on("turn/start", appliedReceipt);
	secondClient.on("turn/start", appliedReceipt);
	await registerAndStart(runtime, firstClient, "hub-a", "ref-a");
	runtime.registerTarget("hub-b", "ref-b", secondClient);

	await runtime.submit({ ...request("send"), hubId: "hub-a", targetRef: "ref-a" });
	await runtime.storage.markAttempted("mutation-1");
	const firstLease = runtime.beginAuthoritativeRead("hub-a", "ref-a", firstClient);
	await runtime.reconcileAuthoritativeRead(firstLease!, readResponse("ref-a", { authoritative: false }));

	await runtime.submit({ ...request("send"), hubId: "hub-b", targetRef: "ref-b" });
	const secondLease = runtime.beginAuthoritativeRead("hub-b", "ref-b", secondClient);
	await runtime.reconcileAuthoritativeRead(secondLease!, readResponse("ref-b"));

	await vi.waitFor(() => expect(secondClient.calls).toHaveLength(1));
	expect(firstClient.calls).toHaveLength(0);
	expect(await runtime.storage.getOutbox("mutation-1")).toMatchObject({ state: "blockedUnknown" });
	await runtime.stop();
});

test("an overlapping read from the same client cannot reopen an older lease", async () => {
	const runtime = new NativeMutationRuntime(openDatabase(), {
		createMutationId: () => "mutation-1",
	});
	const client = new FakeClient("ready");
	client.on("turn/start", appliedReceipt);
	await registerAndStart(runtime, client);
	await runtime.submit(request("send"));

	const oldLease = runtime.beginAuthoritativeRead("hub-1", "ref-1", client);
	const currentLease = runtime.beginAuthoritativeRead("hub-1", "ref-1", client);
	await runtime.reconcileAuthoritativeRead(oldLease!, readResponse("ref-1"));
	expect(client.calls).toHaveLength(0);
	await runtime.reconcileAuthoritativeRead(currentLease!, readResponse("ref-1"));
	await vi.waitFor(() => expect(client.calls).toHaveLength(1));
	await runtime.stop();
});

test("a replaced client and a mismatched raw ref cannot clear the target gate", async () => {
	const runtime = new NativeMutationRuntime(openDatabase(), {
		createMutationId: () => "mutation-1",
	});
	const oldClient = new FakeClient("ready");
	const newClient = new FakeClient("ready");
	newClient.on("turn/start", appliedReceipt);
	await registerAndStart(runtime, oldClient);
	await runtime.submit(request("send"));
	const oldLease = runtime.beginAuthoritativeRead("hub-1", "ref-1", oldClient);
	runtime.registerTarget("hub-1", "ref-1", newClient);
	await runtime.reconcileAuthoritativeRead(oldLease!, readResponse("ref-1"));
	expect(newClient.calls).toHaveLength(0);

	const newLease = runtime.beginAuthoritativeRead("hub-1", "ref-1", newClient);
	await runtime.reconcileAuthoritativeRead(newLease!, readResponse("wrong-ref"));
	expect(newClient.calls).toHaveLength(0);
	await runtime.reconcileAuthoritativeRead(newLease!, readResponse("ref-1"));
	await vi.waitFor(() => expect(newClient.calls).toHaveLength(1));
	await runtime.stop();
});

test("resume-required reads hold even never-attempted work until a later valid read", async () => {
	const runtime = new NativeMutationRuntime(openDatabase(), {
		createMutationId: () => "mutation-1",
	});
	const client = new FakeClient("ready");
	client.on("turn/start", appliedReceipt);
	await registerAndStart(runtime, client);
	await runtime.submit(request("send"));

	const firstLease = runtime.beginAuthoritativeRead("hub-1", "ref-1", client);
	await runtime.reconcileAuthoritativeRead(firstLease!, readResponse("ref-1", { resumeRequired: true }));
	expect(client.calls).toHaveLength(0);

	const secondLease = runtime.beginAuthoritativeRead("hub-1", "ref-1", client);
	await runtime.reconcileAuthoritativeRead(secondLease!, readResponse("ref-1"));
	await vi.waitFor(() => expect(client.calls).toHaveLength(1));
	await runtime.stop();
});

// An offline Send to a fenced session parks and the reconnect flush releases
// it. Only the flush asks for the resume; an ordinary read must never resume a
// session the person has not sent to.
test("a fenced settle resumes the target, an ordinary read does not", async () => {
	const runtime = new NativeMutationRuntime(openDatabase(), {
		createMutationId: () => "mutation-1",
	});
	const client = new FakeClient("ready");
	// The session is fenced until a resume clears it, exactly as the hub's own
	// fence behaves.
	let fenced = true;
	client.on("thread/read", () => readResponse("ref-1", fenced ? { resumeRequired: true } : {}));
	client.on("thread/resume", () => {
		fenced = false;
		return readResponse("ref-1");
	});
	client.on("turn/start", appliedReceipt);
	await registerAndStart(runtime, client);
	await runtime.submit(request("send"));

	// The ordinary read path: fenced work stays held, and nothing resumes.
	const heldLease = runtime.beginAuthoritativeRead("hub-1", "ref-1", client);
	expect(await runtime.reconcileAuthoritativeRead(heldLease!, readResponse("ref-1", { resumeRequired: true }))).toBe(
		"blocked",
	);
	expect(client.calls.filter((call) => call.method === "thread/resume")).toHaveLength(0);
	expect(client.calls.filter((call) => call.method === "turn/start")).toHaveLength(0);

	// The flush's settle: same fenced read, but it resumes the target and then
	// reconciles the unfenced read in that same settle, so the parked row goes
	// without waiting for a flush that a storage-only wake would never send.
	expect(await runtime.settleTarget("hub-1", "ref-1", client, { mayResumeFenced: async () => true })).toBe(
		"reconciled",
	);
	expect(client.calls.filter((call) => call.method === "thread/resume")).toHaveLength(1);
	await vi.waitFor(() => expect(client.calls.filter((call) => call.method === "turn/start")).toHaveLength(1));
	await runtime.stop();
});

// The caller's predicate is asked only after a fence is seen, and its refusal
// is final: a session the person stopped has nothing waiting, and reconnecting
// must not restart it just to deliver a Stop.
test("a fenced settle leaves the session alone when the caller refuses the resume", async () => {
	const runtime = new NativeMutationRuntime(openDatabase(), {
		createMutationId: () => "mutation-1",
	});
	const client = new FakeClient("ready");
	client.on("thread/read", () => readResponse("ref-1", { resumeRequired: true }));
	client.on("turn/start", appliedReceipt);
	await registerAndStart(runtime, client);
	await runtime.submit(request("send"));

	expect(await runtime.settleTarget("hub-1", "ref-1", client, { mayResumeFenced: async () => false })).toBe("blocked");
	expect(client.calls.filter((call) => call.method === "thread/resume")).toHaveLength(0);
	expect(client.calls.filter((call) => call.method === "turn/start")).toHaveLength(0);
	await runtime.stop();
});

// A resume can hand back a different identity. The parked row must move with
// it, keeping its clientMutationId (the daemon's reconciliation key) and taking
// the resumed instance fence, or it dispatches against an instance the daemon
// no longer serves.
test("a resume that changes identity retargets the parked row and publishes the change", async () => {
	const runtime = new NativeMutationRuntime(openDatabase(), { createMutationId: () => "mutation-1" });
	const storage = runtime.storage;
	const client = new FakeClient("ready");
	let resolved = false;
	client.on("thread/read", (params) =>
		readResponse(String(params.ref), resolved ? {} : { resumeRequired: true, threadId: "thread-new" }),
	);
	client.on("thread/resume", () => {
		resolved = true;
		return readResponse("ref-2", { threadId: "thread-new" });
	});
	client.on("turn/start", appliedReceipt);
	await registerAndStart(runtime, client);
	await runtime.submit(request("send"));

	const changes: Array<{ hubId: string; from: string; to: string }> = [];
	const order: string[] = [];
	runtime.subscribeStorage(() => order.push("storage"));
	runtime.subscribeIdentities((change) => {
		order.push("identity");
		changes.push(change);
	});
	await runtime.settleTarget("hub-1", "ref-1", client, { mayResumeFenced: async () => true });
	expect(await storage.listOutbox(nativeMutationTargetKey("hub-1", "ref-1"))).toEqual([]);
	const moved = await storage.listOutbox(nativeMutationTargetKey("hub-1", "ref-2"));
	expect(moved.map((record) => record.clientMutationId)).toEqual(["mutation-1"]);
	// The dispatcher sends the payload verbatim, so the row's own wire ref must
	// move too - a payload still naming ref-1 would be refused however the
	// columns read.
	expect(moved[0]?.payload).toMatchObject({ ref: "ref-2" });
	expect(changes).toEqual([{ hubId: "hub-1", from: "ref-1", to: "ref-2" }]);
	// Storage notification precedes identity publication.
	expect(order.slice(0, 2)).toEqual(["storage", "identity"]);
	await vi.waitFor(() => expect(client.calls.filter((call) => call.method === "turn/start")).toHaveLength(1));
	await runtime.stop();
});

// Both refs can already hold sequence 1. Moving the target before the sequence
// would violate the unique (target_ref, intent_sequence) index and roll the
// whole retarget back, so the two must move together.
test("a retarget into a target that already holds work keeps both rows", async () => {
	let minted = 0;
	const runtime = new NativeMutationRuntime(openDatabase(), {
		createMutationId: () => {
			minted += 1;
			return `m-${minted}`;
		},
	});
	const storage = runtime.storage;
	const client = new FakeClient("ready");
	await registerAndStart(runtime, client);
	await runtime.submit(request("send"));
	await runtime.submit({ ...request("send"), targetRef: "ref-2", threadId: "thread-2", instanceId: "instance-2" });

	const moved = storage.retarget(nativeMutationTargetKey("hub-1", "ref-1"), {
		ref: nativeMutationTargetKey("hub-1", "ref-2"),
		wireRef: "ref-2",
		threadId: "thread-2",
		instanceId: "instance-2",
	});
	expect(moved).toHaveLength(1);
	const rows = await storage.listOutbox(nativeMutationTargetKey("hub-1", "ref-2"));
	expect(rows).toHaveLength(2);
	// Distinct sequences, or the unique index would have rejected the second.
	expect(new Set(rows.map((row) => row.intentSequence)).size).toBe(2);
	await runtime.stop();
});

test("restart-required reads hold even never-attempted work until a later valid read", async () => {
	const runtime = new NativeMutationRuntime(openDatabase(), {
		createMutationId: () => "mutation-1",
	});
	const client = new FakeClient("ready");
	client.on("turn/start", appliedReceipt);
	await registerAndStart(runtime, client);
	await runtime.submit(request("send"));

	// The thread's status carries the restart decision on its own, with no
	// resumeRequired flag riding along, so only the status branch can hold.
	const firstLease = runtime.beginAuthoritativeRead("hub-1", "ref-1", client);
	expect(
		await runtime.reconcileAuthoritativeRead(firstLease!, readResponse("ref-1", { status: "restartRequired" })),
	).toBe("blocked");
	expect(client.calls).toHaveLength(0);

	const secondLease = runtime.beginAuthoritativeRead("hub-1", "ref-1", client);
	expect(await runtime.reconcileAuthoritativeRead(secondLease!, readResponse("ref-1"))).toBe("reconciled");
	await vi.waitFor(() => expect(client.calls).toHaveLength(1));
	await runtime.stop();
});

test("a reconnect re-gates a target until its next authoritative read", async () => {
	let nextId = 0;
	const runtime = new NativeMutationRuntime(openDatabase(), {
		createMutationId: () => `mutation-${++nextId}`,
	});
	const client = new FakeClient("ready");
	client.on("turn/start", appliedReceipt);
	await registerAndStart(runtime, client);
	await runtime.submit(request("send"));
	const firstLease = runtime.beginAuthoritativeRead("hub-1", "ref-1", client);
	await runtime.reconcileAuthoritativeRead(firstLease!, readResponse("ref-1"));
	await vi.waitFor(() => expect(client.calls).toHaveLength(1));

	client.emitStateChange("reconnecting");
	await runtime.submit(request("send"));
	client.emitStateChange("ready");
	await vi.waitFor(() => expect(client.calls).toHaveLength(1));

	const secondLease = runtime.beginAuthoritativeRead("hub-1", "ref-1", client);
	await runtime.reconcileAuthoritativeRead(secondLease!, readResponse("ref-1"));
	await vi.waitFor(() => expect(client.calls).toHaveLength(2));
	await runtime.stop();
});

test("a blocked outcome invalidates an older pending read lease", async () => {
	let releaseResponse!: (error: unknown) => void;
	let requestStarted!: () => void;
	const pendingResponse = new Promise<never>((_resolve, reject) => {
		releaseResponse = reject;
	});
	const started = new Promise<void>((resolve) => {
		requestStarted = resolve;
	});
	const runtime = new NativeMutationRuntime(openDatabase(), {
		createMutationId: () => "mutation-1",
	});
	const client = new FakeClient("ready");
	client.on("turn/start", (params) => {
		requestStarted();
		return pendingResponse as never;
	});
	await registerAndStart(runtime, client);
	await runtime.submit(request("send"));
	const initialLease = runtime.beginAuthoritativeRead("hub-1", "ref-1", client);
	await runtime.reconcileAuthoritativeRead(initialLease!, readResponse("ref-1"));
	await started;

	const olderLease = runtime.beginAuthoritativeRead("hub-1", "ref-1", client);
	releaseResponse(
		new WireError("journal unavailable", -32014, {
			evenerErrorInfo: "mutationOutcomeUnknown",
			clientMutationId: "mutation-1",
			mutationOutcome: "unknown",
			retryDisposition: "blocked",
			cause: "persistenceUnavailable",
		}),
	);
	await vi.waitFor(async () => {
		expect(await runtime.storage.getOutbox("mutation-1")).toMatchObject({ state: "blockedUnknown" });
	});

	expect(await runtime.reconcileAuthoritativeRead(olderLease!, readResponse("ref-1"))).toBe("stale");
	await runtime.connectionReady();
	expect(client.calls).toHaveLength(1);
	await runtime.stop();
});

test("a read lease invalidated during the storage await is rejected after the await", async () => {
	let releaseResponse!: (error: unknown) => void;
	const pendingResponse = new Promise<never>((_resolve, reject) => {
		releaseResponse = reject;
	});
	let requestStarted!: () => void;
	const started = new Promise<void>((resolve) => {
		requestStarted = resolve;
	});
	const runtime = new NativeMutationRuntime(openDatabase(), {
		createMutationId: () => "mutation-1",
	});
	const client = new FakeClient("ready");
	let calls = 0;
	client.on("turn/start", (params) => {
		calls += 1;
		if (calls === 1) {
			requestStarted();
			return pendingResponse as never;
		}
		return appliedReceipt(params);
	});
	await registerAndStart(runtime, client);
	await runtime.submit(request("send"));
	const initialLease = runtime.beginAuthoritativeRead("hub-1", "ref-1", client);
	await runtime.reconcileAuthoritativeRead(initialLease!, readResponse("ref-1"));
	await started;

	// A second read begins reconciling while its lease is still current; the
	// in-flight attempt then reports an unknown blocked outcome while that
	// reconcile is suspended inside its storage await, invalidating the lease
	// mid-flight.
	const midAwaitLease = runtime.beginAuthoritativeRead("hub-1", "ref-1", client);
	const midAwait = runtime.reconcileAuthoritativeRead(midAwaitLease!, readResponse("ref-1"));
	releaseResponse(
		new WireError("journal unavailable", -32014, {
			evenerErrorInfo: "mutationOutcomeUnknown",
			clientMutationId: "mutation-1",
			mutationOutcome: "unknown",
			retryDisposition: "blocked",
			cause: "persistenceUnavailable",
		}),
	);
	expect(await midAwait).toBe("stale");
	expect(client.calls).toHaveLength(1);

	// The fence holds until a later authoritative read, and the retry keeps
	// the original mutation id.
	const laterLease = runtime.beginAuthoritativeRead("hub-1", "ref-1", client);
	await runtime.reconcileAuthoritativeRead(laterLease!, readResponse("ref-1"));
	await vi.waitFor(() => expect(client.calls).toHaveLength(2));
	expect(client.calls[1]?.params).toMatchObject({ clientMutationId: "mutation-1" });
	await runtime.stop();
});

test("a failed blocked-outcome write keeps retry gated until a later read", async () => {
	const database = openDatabase();
	const originalRunSync = database.runSync;
	let failMarkUnknown = false;
	database.runSync = (sql, ...params) => {
		if (failMarkUnknown && sql.includes("UPDATE mutation_outbox SET state = ?") && params[0] === "blockedUnknown")
			throw new Error("journal unavailable");
		return originalRunSync(sql, ...params);
	};
	const intervals: Array<() => void> = [];
	let releaseResponse!: (error: unknown) => void;
	let requestStarted!: () => void;
	const pendingResponse = new Promise<never>((_resolve, reject) => {
		releaseResponse = reject;
	});
	const started = new Promise<void>((resolve) => {
		requestStarted = resolve;
	});
	let calls = 0;
	const runtime = new NativeMutationRuntime(database, {
		createMutationId: () => "mutation-1",
		setInterval: (callback) => {
			intervals.push(callback);
			return intervals.length;
		},
		clearInterval: () => undefined,
	});
	const client = new FakeClient("ready");
	client.on("turn/start", (params) => {
		calls += 1;
		if (calls === 1) {
			requestStarted();
			return pendingResponse as never;
		}
		return appliedReceipt(params);
	});
	await registerAndStart(runtime, client);
	await runtime.submit(request("send"));
	const initialLease = runtime.beginAuthoritativeRead("hub-1", "ref-1", client);
	await runtime.reconcileAuthoritativeRead(initialLease!, readResponse("ref-1"));
	await started;

	failMarkUnknown = true;
	releaseResponse(
		new WireError("journal unavailable", -32014, {
			evenerErrorInfo: "mutationOutcomeUnknown",
			clientMutationId: "mutation-1",
			mutationOutcome: "unknown",
			retryDisposition: "blocked",
			cause: "persistenceUnavailable",
		}),
	);
	await vi.waitFor(async () => {
		expect(await runtime.storage.getOutbox("mutation-1")).toMatchObject({
			state: "submitting",
			attempted: true,
		});
	});

	intervals[0]?.();
	await runtime.connectionReady();
	expect(calls).toBe(1);

	const retryLease = runtime.beginAuthoritativeRead("hub-1", "ref-1", client);
	await runtime.reconcileAuthoritativeRead(retryLease!, readResponse("ref-1"));
	await vi.waitFor(() => expect(calls).toBe(2));
	expect(await runtime.storage.getOutbox("mutation-1")).toBeUndefined();
	await runtime.stop();
});

test("a blocked outcome from a replaced client fences the replacement target", async () => {
	const database = openDatabase();
	const originalRunSync = database.runSync;
	let failMarkUnknown = false;
	database.runSync = (sql, ...params) => {
		if (failMarkUnknown && sql.includes("UPDATE mutation_outbox SET state = ?") && params[0] === "blockedUnknown")
			throw new Error("journal unavailable");
		return originalRunSync(sql, ...params);
	};
	const intervals: Array<() => void> = [];
	let releaseA!: (error: unknown) => void;
	const pendingA = new Promise<never>((_resolve, reject) => {
		releaseA = reject;
	});
	let callsA = 0;
	let callsB = 0;
	const runtime = new NativeMutationRuntime(database, {
		createMutationId: () => "mutation-1",
		setInterval: (callback) => {
			intervals.push(callback);
			return intervals.length;
		},
		clearInterval: () => undefined,
	});
	const clientA = new FakeClient("ready");
	clientA.on("turn/start", () => {
		callsA += 1;
		return pendingA as never;
	});
	const clientB = new FakeClient("ready");
	clientB.on("turn/start", (params) => {
		callsB += 1;
		return appliedReceipt(params);
	});
	runtime.registerTarget("hub-1", "ref-1", clientA);
	await runtime.start();
	await runtime.submit(request("send"));
	const initialLease = runtime.beginAuthoritativeRead("hub-1", "ref-1", clientA);
	await runtime.reconcileAuthoritativeRead(initialLease!, readResponse("ref-1"));
	await vi.waitFor(() => expect(callsA).toBe(1));

	runtime.registerTarget("hub-1", "ref-1", clientB);
	const preOutcomeLease = runtime.beginAuthoritativeRead("hub-1", "ref-1", clientB);
	await runtime.reconcileAuthoritativeRead(preOutcomeLease!, readResponse("ref-1"));
	expect(callsB).toBe(0);

	failMarkUnknown = true;
	releaseA(
		new WireError("journal unavailable", -32014, {
			evenerErrorInfo: "mutationOutcomeUnknown",
			clientMutationId: "mutation-1",
			mutationOutcome: "unknown",
			retryDisposition: "blocked",
			cause: "persistenceUnavailable",
		}),
	);
	await vi.waitFor(async () => {
		expect(await runtime.storage.getOutbox("mutation-1")).toMatchObject({
			state: "submitting",
			attempted: true,
		});
	});
	intervals[0]?.();
	await runtime.connectionReady();
	expect(callsB).toBe(0);

	const laterLease = runtime.beginAuthoritativeRead("hub-1", "ref-1", clientB);
	await runtime.reconcileAuthoritativeRead(laterLease!, readResponse("ref-1"));
	await vi.waitFor(() => expect(callsB).toBe(1));
	expect(clientB.calls[0]?.params).toMatchObject({ clientMutationId: "mutation-1" });
	expect(callsA).toBe(1);
	await runtime.stop();
});

test("confirmed identities settle before absent blocked identities are restored", async () => {
	let nextId = 0;
	const runtime = new NativeMutationRuntime(openDatabase(), {
		createMutationId: () => `mutation-${++nextId}`,
	});
	const client = new FakeClient("ready");
	client.on("turn/start", appliedReceipt);
	await registerAndStart(runtime, client);
	await runtime.submit(request("send"));
	await runtime.submit(request("send"));
	for (const id of ["mutation-1", "mutation-2"]) {
		await runtime.storage.markAttempted(id);
		await runtime.storage.markUnknown(id, "blockedUnknown", { onlyAttempted: true });
	}

	const lease = runtime.beginAuthoritativeRead("hub-1", "ref-1", client);
	await runtime.reconcileAuthoritativeRead(lease!, readResponse("ref-1", { ids: ["mutation-1"] }));

	await vi.waitFor(() => expect(client.calls).toHaveLength(1));
	expect(client.calls[0]?.params).toMatchObject({ clientMutationId: "mutation-2" });
	expect(await runtime.storage.getOutbox("mutation-1")).toBeUndefined();
	await runtime.stop();
});

test("submit durably records while disconnected and dispatches after readiness", async () => {
	let nextId = 0;
	const runtime = new NativeMutationRuntime(openDatabase(), {
		createMutationId: () => `mutation-${++nextId}`,
	});
	const client = new FakeClient("connecting");
	runtime.registerTarget("hub-1", "ref-1", client);
	await runtime.start();

	await runtime.submit(request("send"));
	const queued = await runtime.storage.getOutbox("mutation-1");
	expect(queued?.state).toBe("submitting");
	expect(client.calls).toHaveLength(0);

	const delivered = new Promise<void>((resolve) => {
		client.on("turn/start", (params) => {
			resolve();
			return appliedReceipt(params);
		});
	});
	client.emitStateChange("ready");
	const lease = runtime.beginAuthoritativeRead("hub-1", "ref-1", client);
	await runtime.reconcileAuthoritativeRead(lease!, readResponse("ref-1"));
	await delivered;
	await runtime.connectionReady();

	expect(client.calls).toHaveLength(1);
	expect(await runtime.storage.getOutbox("mutation-1")).toBeUndefined();
});

test("Discard on a message whose delivery couldn't be confirmed lets the next one send", async () => {
	let nextId = 0;
	const runtime = new NativeMutationRuntime(openDatabase(), {
		createMutationId: () => `mutation-${++nextId}`,
	});
	const client = new FakeClient("ready");
	client.on("turn/start", appliedReceipt);
	await registerAndStart(runtime, client);
	const targetKey = nativeMutationTargetKey("hub-1", "ref-1");
	await runtime.submit(request("send"));
	await runtime.storage.markAttempted("mutation-1");
	const lease = runtime.beginAuthoritativeRead("hub-1", "ref-1", client);
	await runtime.reconcileAuthoritativeRead(lease!, readResponse("ref-1", { authoritative: false }));
	expect((await runtime.storage.getOutbox("mutation-1"))?.state).toBe("blockedUnknown");
	await runtime.submit(request("send"));
	expect(await runtime.storage.getOutbox("mutation-2")).toMatchObject({ state: "submitting", attempted: false });

	const changes: string[][] = [];
	runtime.subscribeStorage((targetRefs) => changes.push([...targetRefs]));
	await expect(runtime.discardUndelivered("mutation-1", targetKey)).resolves.toBe(true);
	expect(changes[0]).toEqual([targetKey]);
	await vi.waitFor(() =>
		expect(client.calls.map((call) => (call.params as { clientMutationId: string }).clientMutationId)).toEqual([
			"mutation-2",
		]),
	);
	await runtime.stop();
});

test("Send now on a message a Stop held sends it after that Stop", async () => {
	let nextId = 0;
	const runtime = new NativeMutationRuntime(openDatabase(), {
		createMutationId: () => `mutation-${++nextId}`,
	});
	const client = new FakeClient("connecting");
	client.on("turn/start", appliedReceipt);
	client.on("turn/interrupt", appliedReceipt);
	await registerAndStart(runtime, client);
	const targetKey = nativeMutationTargetKey("hub-1", "ref-1");
	await runtime.submit(request("send"));
	await runtime.submit(request("interrupt"));
	expect((await runtime.storage.getOutbox("mutation-1"))?.state).toBe("canceled");

	await expect(runtime.releaseCanceled("mutation-1", targetKey)).resolves.toBe(true);
	client.emitStateChange("ready");
	const lease = runtime.beginAuthoritativeRead("hub-1", "ref-1", client);
	await runtime.reconcileAuthoritativeRead(lease!, readResponse("ref-1"));

	await vi.waitFor(() =>
		expect(
			client.calls.map((call) => [call.method, (call.params as { clientMutationId: string }).clientMutationId]),
		).toEqual([
			["turn/interrupt", "mutation-2"],
			["turn/start", "mutation-1"],
		]),
	);
	await runtime.stop();
});

// The turn that runs when loseStop's Stop is pressed.
const STOPPED_TURN = "turn-stopped";

// A Stop goes out behind a message it held (mutation-1), its answer is lost
// with the connection, and the phone is connected again. read() is the
// session's own read, and what any later one answers.
async function loseStop({ knowsTurn = true, database = openDatabase() } = {}) {
	let nextId = 0;
	let tick = () => {};
	let now = 1_000;
	const runtime = new NativeMutationRuntime(database, {
		createMutationId: () => `mutation-${++nextId}`,
		now: () => now,
		setInterval: (callback) => {
			tick = callback;
			return 1;
		},
		clearInterval: () => {},
	});
	const client = new FakeClient("connecting");
	client.on("turn/start", appliedReceipt);
	client.on("turn/interrupt", () => {
		throw new Error("connection lost");
	});
	await registerAndStart(runtime, client);
	await runtime.submit(request("send"));
	await runtime.submit({ ...request("interrupt"), ...(knowsTurn ? { runningTurnId: STOPPED_TURN } : {}) });
	client.emitStateChange("ready");
	const read = async (response: ThreadReadResponse) => {
		client.on("thread/read", () => response);
		const lease = runtime.beginAuthoritativeRead("hub-1", "ref-1", client);
		return runtime.reconcileAuthoritativeRead(lease!, response);
	};
	await read(readResponse("ref-1"));
	await vi.waitFor(async () =>
		expect(await runtime.storage.getOutbox("mutation-2")).toMatchObject({ state: "submitting", attempted: true }),
	);
	client.emitStateChange("reconnecting");
	client.emitStateChange("ready");
	const sent = (method: string) =>
		client.calls
			.filter((call) => call.method === method)
			.map((call) => (call.params as { clientMutationId: string }).clientMutationId);
	const scanAfter = (milliseconds: number) => {
		now += milliseconds;
		tick();
	};
	return { runtime, client, read, sent, scanAfter };
}

const NO_DAEMON = { servedFrom: "saved-index" };

function savedRead(facts: object = NO_DAEMON, status = "notLoaded", resumeRequired = false): ThreadReadResponse {
	return { ...readResponse("ref-1", { status, authoritative: false, resumeRequired }), ...facts };
}

// The answer of a daemon that runs loseStop's session.
function liveRead(evener: object, turns: object[] = [], answer: object = {}): ThreadReadResponse {
	const response = readResponse("ref-1", { status: "active" });
	return {
		...response,
		...answer,
		thread: { ...response.thread, turns, evener: { ...response.thread.evener, ...evener } },
	} as ThreadReadResponse;
}

test.each(["before", "after"])(
	"a Stop whose session lost its daemon lets a message written %s the read go",
	async (written) => {
		const { runtime, read, sent } = await loseStop();
		if (written === "before") await runtime.submit(request("send"));
		await read(savedRead());
		if (written === "after") await runtime.submit(request("send"));
		await vi.waitFor(() => expect(sent("turn/start")).toEqual(["mutation-3"]));
		expect(await runtime.storage.getOutbox("mutation-2")).toBeUndefined();
		expect(sent("turn/interrupt")).toEqual(["mutation-2"]);
		// What the Stop held waits for the person, as after an answered one.
		expect(await runtime.storage.getOutbox("mutation-1")).toMatchObject({ state: "canceled" });
		expect(await runtime.storage.readStopEpoch(nativeMutationTargetKey("hub-1", "ref-1"))).toBe(1);
		await runtime.stop();
	},
);

test("a lost Stop that holds no message ends the turn its session runs again", async () => {
	const { runtime, client, read, sent } = await loseStop();
	await read(savedRead());
	// The dispatch that read started, and one more look at the waiting work.
	await runtime.connectionReady();
	expect(sent("turn/interrupt")).toEqual(["mutation-2"]);
	expect(await runtime.storage.getOutbox("mutation-2")).toMatchObject({ state: "blockedUnknown" });

	client.on("turn/interrupt", appliedReceipt);
	await read(liveRead({ activeTurnId: STOPPED_TURN }));
	await vi.waitFor(() => expect(sent("turn/interrupt")).toEqual(["mutation-2", "mutation-2"]));
	await vi.waitFor(async () => expect(await runtime.storage.getOutbox("mutation-2")).toBeUndefined());
	await runtime.stop();
});

test.each([
	["still runs", liveRead({ activeTurnId: STOPPED_TURN }), true],
	["is unfinished and about to run again", liveRead({}, [{ id: STOPPED_TURN, status: "inProgress" }]), true],
	[
		"waits as input that is about to run",
		liveRead({ pendingMutations: [{ clientMutationId: "elsewhere", method: "turn/start", turnId: STOPPED_TURN }] }),
		true,
	],
	["is not among the changes the answer carries", liveRead({}, [], { deltaOnly: true }), true],
	["ended before another one began", liveRead({ activeTurnId: "turn-later" }), false],
	["ended", liveRead({}, [{ id: STOPPED_TURN, status: "completed" }]), false],
	[
		"ended, as the changes say",
		liveRead({}, [], { deltaOnly: true, changes: { turns: [{ id: STOPPED_TURN, status: "interrupted" }] } }),
		false,
	],
	["is not in the history", liveRead({}, [{ id: "turn-later", status: "completed" }]), false],
])("a lost Stop goes again only while the turn it was pressed against can run: it %s", async (_name, live, goes) => {
	for (const stoppedBetween of [true, false]) {
		const { runtime, client, read, sent } = await loseStop();
		if (stoppedBetween) await read(savedRead());
		client.on("turn/interrupt", appliedReceipt);
		await read(live);
		await runtime.connectionReady();
		await vi.waitFor(async () => expect(await runtime.storage.getOutbox("mutation-2")).toBeUndefined());
		expect(sent("turn/interrupt")).toHaveLength(goes ? 2 : 1);
		await runtime.stop();
	}
});

test.each([
	["no daemon runs its session", savedRead()],
	["a daemon runs its session", liveRead({ activeTurnId: STOPPED_TURN })],
])("a lost Stop is over when the app does not know its turn and %s", async (_name, response) => {
	const { runtime, client, read, sent } = await loseStop({ knowsTurn: false });
	client.on("turn/interrupt", appliedReceipt);
	await read(response);
	await runtime.connectionReady();
	expect(await runtime.storage.getOutbox("mutation-2")).toBeUndefined();
	expect(sent("turn/interrupt")).toEqual(["mutation-2"]);
	await runtime.stop();
});

test("a lost Stop does not outlive the app", async () => {
	const database = openDatabase();
	const { runtime, read } = await loseStop({ database });
	await read(savedRead());
	expect(await runtime.storage.getOutbox("mutation-2")).toMatchObject({ state: "blockedUnknown" });
	await runtime.stop();

	const restarted = new NativeMutationRuntime(database, { createMutationId: () => "unused" });
	const client = new FakeClient("ready");
	await registerAndStart(restarted, client);
	const lease = restarted.beginAuthoritativeRead("hub-1", "ref-1", client);
	await restarted.reconcileAuthoritativeRead(lease!, liveRead({ activeTurnId: STOPPED_TURN }));
	await restarted.connectionReady();
	expect(await restarted.storage.getOutbox("mutation-2")).toBeUndefined();
	expect(client.calls).toEqual([]);
	await restarted.stop();
});

test("a lost Stop holds the lost message before it, and lets that message go once the person sends it", async () => {
	const { runtime, client, read, sent } = await loseStop();
	client.on("turn/interrupt", appliedReceipt);
	client.on("turn/start", () => {
		throw new Error("connection lost");
	});
	await runtime.submit(request("send"));
	await read(readResponse("ref-1", { status: "active" }));
	await vi.waitFor(async () =>
		expect(await runtime.storage.getOutbox("mutation-3")).toMatchObject({ state: "submitting", attempted: true }),
	);
	// The Stop's answer is lost as well.
	await runtime.submit({ ...request("interrupt"), runningTurnId: STOPPED_TURN });
	await runtime.storage.markAttempted("mutation-4");
	client.on("turn/start", appliedReceipt);
	await read(savedRead());
	await runtime.connectionReady();
	expect(await runtime.storage.getOutbox("mutation-3")).toMatchObject({ state: "canceled" });
	expect(await runtime.storage.getOutbox("mutation-4")).toMatchObject({ state: "blockedUnknown" });
	expect(sent("turn/start")).toEqual(["mutation-3"]);

	const targetKey = nativeMutationTargetKey("hub-1", "ref-1");
	await expect(runtime.releaseCanceled("mutation-3", targetKey)).resolves.toBe(true);
	await runtime.connectionReady();
	await vi.waitFor(() => expect(sent("turn/start")).toEqual(["mutation-3", "mutation-3"]));
	expect(await runtime.storage.getOutbox("mutation-4")).toBeUndefined();
	await runtime.stop();
});

test("a message behind a lost Stop goes once its session can be read again", async () => {
	const { runtime, client, read, sent, scanAfter } = await loseStop();
	await read(savedRead());
	client.on("thread/read", () => {
		throw new Error("read failed");
	});
	const reads = () => client.calls.filter((call) => call.method === "thread/read").length;
	await runtime.submit(request("send"));
	await vi.waitFor(() => expect(reads()).toBe(1));
	expect(sent("turn/start")).toEqual([]);

	client.on("thread/read", () => savedRead());
	// The next look is paced, however often waiting work is scanned.
	scanAfter(2_000);
	await runtime.connectionReady();
	expect(reads()).toBe(1);
	scanAfter(30_000);
	await vi.waitFor(() => expect(sent("turn/start")).toEqual(["mutation-3"]));
	await runtime.stop();
});

test.each([
	["the live read failed", savedRead({ servedFrom: "saved-index", fallbackReason: "live-read-failed" })],
	["the hub sends no serving facts", savedRead({})],
	["the daemon needs a restart", savedRead(NO_DAEMON, "restartRequired")],
])("a lost Stop keeps its place while its daemon may still run: %s", async (_name, response) => {
	const { runtime, read, sent } = await loseStop();
	await runtime.submit(request("send"));
	await read(response);
	await runtime.connectionReady();
	expect(await runtime.storage.getOutbox("mutation-2")).toMatchObject({ state: "blockedUnknown" });
	expect(await runtime.storage.getOutbox("mutation-3")).toMatchObject({ state: "submitting", attempted: false });
	expect(sent("turn/start")).toEqual([]);
	await runtime.stop();
});

test("a lost Stop settles on a stopped session that needs a resume, and messages wait for that resume", async () => {
	const { runtime, read, sent } = await loseStop();
	await runtime.submit(request("send"));
	expect(await read(savedRead(NO_DAEMON, "notLoaded", true))).toBe("blocked");
	expect(await runtime.storage.getOutbox("mutation-2")).toBeUndefined();
	expect(await runtime.storage.getOutbox("mutation-3")).toMatchObject({ state: "submitting", attempted: false });
	expect(sent("turn/start")).toEqual([]);
	await runtime.stop();
});

test("cleanup of an old registration cannot remove a replacement for the same target", async () => {
	const runtime = new NativeMutationRuntime(openDatabase(), {
		createMutationId: () => "mutation-1",
	});
	const firstClient = new FakeClient("connecting");
	const replacementClient = new FakeClient("connecting");
	const unregisterFirst = runtime.registerTarget("hub-1", "ref-1", firstClient);
	const unregisterReplacement = runtime.registerTarget("hub-1", "ref-1", replacementClient);
	runtime.registerTarget("hub-1", "ref-1", null);
	unregisterFirst();

	const delivered = new Promise<void>((resolve) => {
		replacementClient.on("turn/start", (params) => {
			resolve();
			return appliedReceipt(params);
		});
	});
	await runtime.submit(request("send"));
	firstClient.emitStateChange("ready");
	replacementClient.emitStateChange("ready");
	const lease = runtime.beginAuthoritativeRead("hub-1", "ref-1", replacementClient);
	await runtime.reconcileAuthoritativeRead(lease!, readResponse("ref-1"));
	await delivered;

	expect(firstClient.calls).toHaveLength(0);
	expect(replacementClient.calls).toHaveLength(1);
	unregisterReplacement();
});

test("same raw ref stays isolated by hub across dispatch and restart", async () => {
	let nextId = 0;
	const sharedDatabase = openDatabase();
	const runtime = new NativeMutationRuntime(sharedDatabase, {
		createMutationId: () => `mutation-${++nextId}`,
	});
	const firstClient = new FakeClient("connecting");
	const secondClient = new FakeClient("connecting");
	runtime.registerTarget("hub-a", "shared-ref", firstClient);
	runtime.registerTarget("hub-b", "shared-ref", secondClient);

	await runtime.submit({ ...request("send"), hubId: "hub-a", targetRef: "shared-ref" });
	await runtime.submit({ ...request("send"), hubId: "hub-b", targetRef: "shared-ref" });
	expect(await runtime.storage.listTargetRefs()).toEqual([
		nativeMutationTargetKey("hub-a", "shared-ref"),
		nativeMutationTargetKey("hub-b", "shared-ref"),
	]);

	const firstDelivered = new Promise<void>((resolve) => {
		firstClient.on("turn/start", (params) => {
			resolve();
			return appliedReceipt(params);
		});
	});
	firstClient.emitStateChange("ready");
	const firstLease = runtime.beginAuthoritativeRead("hub-a", "shared-ref", firstClient);
	await runtime.reconcileAuthoritativeRead(firstLease!, readResponse("shared-ref"));
	await firstDelivered;
	expect(firstClient.calls[0]?.params).toMatchObject({ ref: "shared-ref" });
	expect(secondClient.calls).toHaveLength(0);
	await runtime.stop();

	const secondDelivered = new Promise<void>((resolve) => {
		secondClient.on("turn/start", (params) => {
			resolve();
			return appliedReceipt(params);
		});
	});
	const restarted = new NativeMutationRuntime(sharedDatabase, {
		createMutationId: () => `restart-${++nextId}`,
	});
	restarted.registerTarget("hub-b", "shared-ref", secondClient);
	await restarted.start();
	secondClient.emitStateChange("ready");
	const secondLease = restarted.beginAuthoritativeRead("hub-b", "shared-ref", secondClient);
	await restarted.reconcileAuthoritativeRead(secondLease!, readResponse("shared-ref"));
	await secondDelivered;
	expect(secondClient.calls[0]?.params).toMatchObject({ ref: "shared-ref" });
	await restarted.stop();
});

test("a ready target dispatches while another target remains unresolved", async () => {
	let nextId = 0;
	const runtime = new NativeMutationRuntime(openDatabase(), {
		createMutationId: () => `mutation-${++nextId}`,
	});
	const firstClient = new FakeClient("connecting");
	const secondClient = new FakeClient("connecting");
	runtime.registerTarget("hub-a", "ref-a", firstClient);
	runtime.registerTarget("hub-b", "ref-b", secondClient);
	await runtime.start();

	let releaseFirst!: () => void;
	const firstStarted = new Promise<void>((resolve) => {
		firstClient.on("turn/start", (params) => {
			resolve();
			return new Promise((resolveResponse) => {
				releaseFirst = () => resolveResponse(appliedReceipt(params));
			});
		});
	});
	const secondDelivered = new Promise<void>((resolve) => {
		secondClient.on("turn/start", (params) => {
			resolve();
			return appliedReceipt(params);
		});
	});
	await runtime.submit({ ...request("send"), hubId: "hub-a", targetRef: "ref-a" });
	await runtime.submit({ ...request("send"), hubId: "hub-b", targetRef: "ref-b" });

	firstClient.emitStateChange("ready");
	const firstLease = runtime.beginAuthoritativeRead("hub-a", "ref-a", firstClient);
	await runtime.reconcileAuthoritativeRead(firstLease!, readResponse("ref-a"));
	await firstStarted;
	secondClient.emitStateChange("ready");
	const secondLease = runtime.beginAuthoritativeRead("hub-b", "ref-b", secondClient);
	await runtime.reconcileAuthoritativeRead(secondLease!, readResponse("ref-b"));
	await secondDelivered;
	expect(secondClient.calls).toHaveLength(1);

	releaseFirst();
	await vi.waitFor(async () => {
		expect(await runtime.storage.getOutbox("mutation-1")).toBeUndefined();
		expect(await runtime.storage.getOutbox("mutation-2")).toBeUndefined();
	});
	await runtime.stop();
});

test("stop fences the next queued send while an in-flight request settles", async () => {
	let nextId = 0;
	const runtime = new NativeMutationRuntime(openDatabase(), {
		createMutationId: () => `mutation-${++nextId}`,
	});
	const client = new FakeClient("connecting");
	runtime.registerTarget("hub-1", "ref-1", client);
	let releaseFirst!: () => void;
	const firstStarted = new Promise<void>((resolve) => {
		client.on("turn/start", (params) => {
			resolve();
			return new Promise((resolveResponse) => {
				releaseFirst = () => resolveResponse(appliedReceipt(params));
			});
		});
	});
	let releaseSecond!: () => void;
	let resolveSecondStarted!: () => void;
	const secondStarted = new Promise<void>((resolve) => {
		resolveSecondStarted = resolve;
	});
	let secondAttempts = 0;
	client.on("turn/queue", (params) => {
		secondAttempts += 1;
		if (secondAttempts === 1) {
			resolveSecondStarted();
			return new Promise((resolveResponse) => {
				releaseSecond = () => resolveResponse(appliedReceipt(params));
			});
		}
		return appliedReceipt(params);
	});
	await runtime.start();
	await runtime.submit(request("send"));
	await runtime.submit(request("queue"));
	client.emitStateChange("ready");
	const lease = runtime.beginAuthoritativeRead("hub-1", "ref-1", client);
	await runtime.reconcileAuthoritativeRead(lease!, readResponse("ref-1"));
	await firstStarted;
	await runtime.stop();

	releaseFirst();
	await vi.waitFor(async () => {
		expect(await runtime.storage.getOutbox("mutation-1")).toBeUndefined();
	});
	expect(client.calls).toHaveLength(1);
	expect(await runtime.storage.getOutbox("mutation-2")).toMatchObject({ state: "submitting" });

	await runtime.start();
	await secondStarted;
	expect(client.calls).toHaveLength(2);
	releaseSecond();
	await vi.waitFor(async () => {
		expect(await runtime.storage.getOutbox("mutation-2")).toBeUndefined();
	});
	expect(secondAttempts).toBe(1);
	await runtime.stop();
});

test("an interval retries a ready transport failure with the same mutation id", async () => {
	let nextId = 0;
	const intervals: Array<() => void> = [];
	const cleared: number[] = [];
	const runtime = new NativeMutationRuntime(openDatabase(), {
		createMutationId: () => `mutation-${++nextId}`,
		setInterval: (callback) => {
			intervals.push(callback);
			return intervals.length;
		},
		clearInterval: (intervalId) => cleared.push(intervalId),
	});
	const client = new FakeClient("connecting");
	runtime.registerTarget("hub-1", "ref-1", client);
	const attempts: string[] = [];
	let firstAttempt!: () => void;
	let retryAttempt!: () => void;
	const firstAttemptStarted = new Promise<void>((resolve) => {
		firstAttempt = resolve;
	});
	const retryAttemptStarted = new Promise<void>((resolve) => {
		retryAttempt = resolve;
	});
	client.on("turn/start", (params) => {
		const { clientMutationId } = params as { clientMutationId: string };
		attempts.push(clientMutationId);
		if (attempts.length === 1) {
			firstAttempt();
			return Promise.reject(new Error("transport timeout")) as never;
		}
		retryAttempt();
		return appliedReceipt(params);
	});

	await runtime.start();
	expect(intervals).toHaveLength(1);
	await runtime.submit(request("send"));
	client.emitStateChange("ready");
	const lease = runtime.beginAuthoritativeRead("hub-1", "ref-1", client);
	await runtime.reconcileAuthoritativeRead(lease!, readResponse("ref-1"));
	await firstAttemptStarted;
	await vi.waitFor(async () => {
		expect(await runtime.storage.getOutbox("mutation-1")).toMatchObject({
			state: "submitting",
			attempted: true,
		});
	});

	await vi.waitFor(() => {
		intervals[0]?.();
		expect(attempts).toHaveLength(2);
	});
	await retryAttemptStarted;
	expect(attempts).toEqual(["mutation-1", "mutation-1"]);
	await vi.waitFor(async () => {
		expect(await runtime.storage.getOutbox("mutation-1")).toBeUndefined();
	});

	await runtime.stop();
	expect(cleared).toEqual([1]);
	await runtime.start();
	expect(intervals).toHaveLength(2);
	await runtime.stop();
	expect(cleared).toEqual([1, 2]);
});

test("stop cancels queued never-attempted work and the interrupt still dispatches", async () => {
	let nextId = 0;
	const runtime = new NativeMutationRuntime(openDatabase(), {
		createMutationId: () => `mutation-${++nextId}`,
	});
	const client = new FakeClient("connecting");
	client.on("turn/interrupt", appliedReceipt);
	runtime.registerTarget("hub-1", "ref-1", client);
	await runtime.start();

	await runtime.submit(request("send"));
	await runtime.submit(request("queue"));
	await runtime.submit(request("interrupt"));
	expect(await runtime.storage.getOutbox("mutation-1")).toMatchObject({ state: "canceled" });
	expect(await runtime.storage.getOutbox("mutation-2")).toMatchObject({ state: "canceled" });
	expect(client.calls).toHaveLength(0);

	client.emitStateChange("ready");
	const lease = runtime.beginAuthoritativeRead("hub-1", "ref-1", client);
	await runtime.reconcileAuthoritativeRead(lease!, readResponse("ref-1"));
	await vi.waitFor(() => expect(client.calls).toHaveLength(1));
	expect(client.calls[0]?.params).toMatchObject({
		ref: "ref-1",
		clientMutationId: "mutation-3",
	});
	expect(await runtime.storage.getOutbox("mutation-1")).toMatchObject({ state: "canceled" });
	await vi.waitFor(async () => {
		expect(await runtime.storage.getOutbox("mutation-3")).toBeUndefined();
	});
	await runtime.stop();
});

test("a stop landing between a submission's capture and its commit cancels the row", async () => {
	let nextId = 0;
	const runtime = new NativeMutationRuntime(openDatabase(), {
		createMutationId: () => `mutation-${++nextId}`,
	});
	const client = new FakeClient("connecting");
	client.on("turn/interrupt", appliedReceipt);
	runtime.registerTarget("hub-1", "ref-1", client);
	await runtime.start();

	// The send captures its click-time stop epoch first; the Stop's combined
	// write commits while the send is still between that capture and its
	// durable commit, so the send must commit born-canceled.
	const submission = runtime.submit(request("send"));
	await runtime.submit(request("interrupt"));
	await submission;
	expect(await runtime.storage.getOutbox("mutation-2")).toMatchObject({ state: "canceled" });
	expect(client.calls).toHaveLength(0);

	client.emitStateChange("ready");
	const lease = runtime.beginAuthoritativeRead("hub-1", "ref-1", client);
	await runtime.reconcileAuthoritativeRead(lease!, readResponse("ref-1"));
	await vi.waitFor(() => expect(client.calls).toHaveLength(1));
	expect(client.calls[0]?.params).toMatchObject({ clientMutationId: "mutation-1" });
	await runtime.stop();
});

test("the storage's cross-store id rejection never fences the runtime's same-id retry", async () => {
	// The id source is adversarial on purpose: #2043's guard exists for a
	// generator that repeats an id, and every enqueue below asks for
	// "mutation-1" until a healthy "mutation-2" proves the runtime survived
	// the rejections.
	const ids = ["mutation-1", "mutation-1", "mutation-1", "mutation-2"];
	let nextId = 0;
	const intervals: Array<() => void> = [];
	const runtime = new NativeMutationRuntime(openDatabase(), {
		createMutationId: () => ids[nextId++]!,
		setInterval: (callback) => {
			intervals.push(callback);
			return intervals.length;
		},
		clearInterval: () => undefined,
	});
	const client = new FakeClient("ready");
	const attempts: string[] = [];
	let firstAttempt!: () => void;
	const firstAttemptStarted = new Promise<void>((resolve) => {
		firstAttempt = resolve;
	});
	client.on("turn/start", (params) => {
		const { clientMutationId } = params as { clientMutationId: string };
		attempts.push(clientMutationId);
		if (attempts.length === 1) {
			firstAttempt();
			return Promise.reject(new Error("transport timeout")) as never;
		}
		return appliedReceipt(params);
	});
	await registerAndStart(runtime, client);
	const lease = runtime.beginAuthoritativeRead("hub-1", "ref-1", client);
	await runtime.reconcileAuthoritativeRead(lease!, readResponse("ref-1"));

	await runtime.submit(request("send"));
	await firstAttemptStarted;
	await vi.waitFor(async () => {
		expect(await runtime.storage.getOutbox("mutation-1")).toMatchObject({
			state: "submitting",
			attempted: true,
		});
	});

	// A fresh enqueue colliding with the still-active first record is
	// rejected by the storage's cross-store guard, and its sequence
	// allocation rolls back with it.
	await expect(runtime.submit(request("send"))).rejects.toThrow(/already active/);

	// The retry of the active record re-dispatches the stored row: no new
	// enqueue, so the guard never applies, and the id on the wire repeats.
	await vi.waitFor(() => {
		intervals[0]?.();
		expect(attempts).toEqual(["mutation-1", "mutation-1"]);
	});
	await vi.waitFor(async () => {
		expect(await runtime.storage.getOutbox("mutation-1")).toBeUndefined();
	});

	// The applied record now owns its id from the optimistic store, so the
	// same adversarial id is still rejected cross-store, not just table-local.
	await expect(runtime.submit(request("send"))).rejects.toThrow(/already active/);

	// The runtime is unharmed: a fresh id enqueues, dispatches, and the
	// rolled-back allocations left intentSequence gap-free.
	await runtime.submit(request("send"));
	await vi.waitFor(() => expect(attempts).toHaveLength(3));
	expect(attempts[2]).toBe("mutation-2");
	const settled = await runtime.storage.getOptimistic("mutation-2");
	expect(settled).toMatchObject({ state: "accepted", intentSequence: 2 });
	await runtime.stop();
});

test("submit resolves at the durable enqueue boundary", async () => {
	let release!: (value: unknown) => void;
	const pendingResponse = new Promise<unknown>((resolve) => {
		release = resolve;
	});
	const runtime = new NativeMutationRuntime(openDatabase(), {
		createMutationId: () => "mutation-1",
	});
	const client = new FakeClient("ready");
	let requestStarted!: () => void;
	const started = new Promise<void>((resolve) => {
		requestStarted = resolve;
	});
	client.on("turn/start", () => {
		requestStarted();
		return pendingResponse as never;
	});
	runtime.registerTarget("hub-1", "ref-1", client);
	await runtime.start();
	const lease = runtime.beginAuthoritativeRead("hub-1", "ref-1", client);
	await runtime.reconcileAuthoritativeRead(lease!, readResponse("ref-1"));

	const submission = runtime.submit(request("send"));
	await started;
	// The wire response stays held, so a submit that waited for the outcome
	// would never settle and this await would hang. Resolving here proves the
	// durable enqueue boundary alone released submit, while the record is
	// still in flight with no outcome processed.
	await submission;
	expect(await runtime.storage.getOutbox("mutation-1")).toMatchObject({
		state: "submitting",
		attempted: true,
	});

	release({
		receipt: {
			clientMutationId: "mutation-1",
			disposition: "applied",
			threadId: "thread-1",
			turnId: "turn-1",
			projectionState: "pending",
		},
		turn: { id: "turn-1" },
	} as never);
	await vi.waitFor(async () => {
		expect(await runtime.storage.getOutbox("mutation-1")).toBeUndefined();
	});
	await runtime.stop();
});

// A real SQLITE_READONLY from the engine: every outbox write is refused, as on
// a phone whose storage went read-only under the app.
function refuseWrites(db: SqliteDoubleDatabase): void {
	db.exec("PRAGMA query_only = ON");
}

// node:sqlite's errcode for SQLITE_READONLY; expo-sqlite has no structured code.
const SQLITE_READONLY = 8;

async function readyRuntimeWithClient(createMutationId?: () => string, port: SqliteSync = openDatabase()) {
	const runtime = new NativeMutationRuntime(port, { createMutationId });
	const client = new FakeClient("ready");
	runtime.registerTarget("hub-1", "ref-1", client);
	await runtime.start();
	return { runtime, client };
}

test.each([
	["send", "turn/start", {}],
	["queue", "turn/queue", {}],
	["steer", "turn/steer", {}],
	["steer", "turn/drainAsSteer", { expectedQueueRevision: 7 }],
] as const)(
	"a %s on %s whose outbox write is refused by storage goes out as a plain request",
	async (kind, method, extra) => {
		const { runtime, client } = await readyRuntimeWithClient();
		client.on(method as never, (params) => appliedReceipt(params));
		refuseWrites(database!);

		await runtime.submit({ ...request(kind), ...extra });

		expect(client.calls).toHaveLength(1);
		expect(client.calls[0]).toMatchObject({
			method,
			params: { ref: "ref-1", expectedInstanceId: "instance-1", ...extra },
		});
		expect((client.calls[0]?.params as { clientMutationId?: string }).clientMutationId).toEqual(expect.any(String));
		expect(await runtime.storage.listOutbox(nativeMutationTargetKey("hub-1", "ref-1"))).toEqual([]);
		await runtime.stop();
	},
);

test("a direct send is remembered as this phone's", async () => {
	const { runtime, client } = await readyRuntimeWithClient();
	client.on("turn/start", (params) => appliedReceipt(params));
	refuseWrites(database!);

	await runtime.submit(request("send"));

	const sent = (client.calls[0]?.params as { clientMutationId: string }).clientMutationId;
	expect(runtime.submittedHere(nativeMutationTargetKey("hub-1", "ref-1")).has(sent)).toBe(true);
	await runtime.stop();
});

test("a direct fallback returns the request's clientMutationId as a local admission", async () => {
	const { runtime, client } = await readyRuntimeWithClient(() => "mutation-1");
	client.on("turn/start", (params) => appliedReceipt(params));
	refuseWrites(database!);

	const admission = await runtime.submit(request("send"));

	expect(client.calls).toHaveLength(1);
	expect((client.calls[0]?.params as { clientMutationId?: string }).clientMutationId).toBe("mutation-1");
	expect(admission).toEqual({ clientMutationId: "mutation-1" });
	expect(admission).not.toHaveProperty("receipt");
	await runtime.stop();
});

test("a false precondition refuses before the durable enqueue", async () => {
	const { runtime, client } = await readyRuntimeWithClient();
	client.on("turn/start", (params) => appliedReceipt(params));
	const precondition = vi.fn(() => false);

	await expect(runtime.submit({ ...request("send"), precondition })).rejects.toBeInstanceOf(MutationNotSentError);

	expect(precondition).toHaveBeenCalledTimes(1);
	expect(await runtime.storage.listOutbox(nativeMutationTargetKey("hub-1", "ref-1"))).toEqual([]);
	expect(client.calls).toHaveLength(0);
	await runtime.stop();
});

test("a precondition rechecked immediately before the storage fallback can still refuse it", async () => {
	const { runtime, client } = await readyRuntimeWithClient();
	client.on("turn/start", (params) => appliedReceipt(params));
	refuseWrites(database!);
	let checks = 0;
	const precondition = () => {
		checks += 1;
		return checks === 1;
	};

	await expect(runtime.submit({ ...request("send"), precondition })).rejects.toBeInstanceOf(MutationNotSentError);

	// Once before the enqueue, once again immediately before the direct request.
	expect(checks).toBe(2);
	expect(client.calls).toHaveLength(0);
	await runtime.stop();
});

test("a direct drain settles the queued messages it consumed once storage answers", async () => {
	let nextId = 0;
	const { runtime, client } = await readyRuntimeWithClient(() => `mutation-${++nextId}`);
	client.on("turn/queue", (params) => appliedReceipt(params));
	const lease = runtime.beginAuthoritativeRead("hub-1", "ref-1", client);
	await runtime.reconcileAuthoritativeRead(lease!, readResponse("ref-1"));
	await runtime.submit(request("queue"));
	await vi.waitFor(async () => {
		expect(await runtime.storage.getOptimistic("mutation-1")).toMatchObject({ state: "accepted" });
	});
	client.on("turn/drainAsSteer", (params) => {
		database!.exec("PRAGMA query_only = OFF");
		const response = appliedReceipt(params) as { receipt: object };
		return { receipt: { ...response.receipt, consumedClientMutationIds: ["mutation-1"] } } as never;
	});
	refuseWrites(database!);

	await runtime.submit({ ...request("steer"), expectedQueueRevision: 7 });

	expect(await runtime.storage.getOptimistic("mutation-1")).toBeUndefined();
	await runtime.stop();
});

test("a drain's consumed messages left unsettled by a refused write settle on the next authoritative read", async () => {
	let nextId = 0;
	const { runtime, client } = await readyRuntimeWithClient(() => `mutation-${++nextId}`);
	client.on("turn/queue", (params) => appliedReceipt(params));
	const lease = runtime.beginAuthoritativeRead("hub-1", "ref-1", client);
	await runtime.reconcileAuthoritativeRead(lease!, readResponse("ref-1"));
	await runtime.submit(request("queue"));
	await vi.waitFor(async () => {
		expect(await runtime.storage.getOptimistic("mutation-1")).toMatchObject({ state: "accepted" });
	});
	client.on("turn/drainAsSteer", (params) => {
		const response = appliedReceipt(params) as { receipt: object };
		return { receipt: { ...response.receipt, consumedClientMutationIds: ["mutation-1"] } } as never;
	});
	refuseWrites(database!);

	await runtime.submit({ ...request("steer"), expectedQueueRevision: 7 });
	expect(await runtime.storage.getOptimistic("mutation-1")).toMatchObject({ state: "accepted" });

	database!.exec("PRAGMA query_only = OFF");
	const reread = runtime.beginAuthoritativeRead("hub-1", "ref-1", client);
	await runtime.reconcileAuthoritativeRead(reread!, readResponse("ref-1"));
	expect(await runtime.storage.getOptimistic("mutation-1")).toBeUndefined();
	await runtime.stop();
});

test("a drain's consumed ids a stop caught before a read survive it and settle on the reload", async () => {
	let nextId = 0;
	const sharedDatabase = openDatabase();
	const { runtime, client } = await readyRuntimeWithClient(() => `mutation-${++nextId}`, sharedDatabase);
	client.on("turn/queue", (params) => appliedReceipt(params));
	const lease = runtime.beginAuthoritativeRead("hub-1", "ref-1", client);
	await runtime.reconcileAuthoritativeRead(lease!, readResponse("ref-1"));
	await runtime.submit(request("queue"));
	await vi.waitFor(async () => {
		expect(await runtime.storage.getOptimistic("mutation-1")).toMatchObject({ state: "accepted" });
	});
	client.on("turn/drainAsSteer", (params) => {
		const response = appliedReceipt(params) as { receipt: object };
		return { receipt: { ...response.receipt, consumedClientMutationIds: ["mutation-1"] } } as never;
	});
	refuseWrites(database!);

	await runtime.submit({ ...request("steer"), expectedQueueRevision: 7 });
	expect(await runtime.storage.getOptimistic("mutation-1")).toMatchObject({ state: "accepted" });

	// Storage answers again, but nothing triggers a settle before the stop -
	// and the ids live only in memory until some trigger writes them durably
	// - so what the stop writes is what the reload settles from.
	database!.exec("PRAGMA query_only = OFF");
	await runtime.stop();

	const reloaded = new NativeMutationRuntime(sharedDatabase);
	await reloaded.start();
	expect(await reloaded.storage.getOptimistic("mutation-1")).toBeUndefined();
	await reloaded.stop();
});

// SQLITE_FULL rolls the transaction back itself, so the savepoint's own
// rollback fails too; the send must still see the full-disk error.
test("a send on a full disk goes out as a plain request", async () => {
	const { runtime, client } = await readyRuntimeWithClient();
	client.on("turn/start", (params) => appliedReceipt(params));
	const { page_count: pages } = database!.prepare("PRAGMA page_count").get() as { page_count: number };
	database!.exec(`PRAGMA max_page_count = ${pages}`);

	await runtime.submit({ ...request("send"), input: [{ type: "text", text: "x".repeat(200_000) }] });

	expect(client.calls).toHaveLength(1);
	await runtime.stop();
});

test("a direct send the daemon refuses rejects, so the draft stays", async () => {
	const { runtime, client } = await readyRuntimeWithClient();
	const refusal = new WireError("refused", -32000);
	client.on("turn/start", () => {
		throw refusal;
	});
	refuseWrites(database!);

	await expect(runtime.submit(request("send"))).rejects.toBe(refusal);
	await runtime.stop();
});

test("a refused write with no ready connection still fails the send with the storage error", async () => {
	const runtime = new NativeMutationRuntime(openDatabase());
	const client = new FakeClient("connecting");
	runtime.registerTarget("hub-1", "ref-1", client);
	await runtime.start();
	refuseWrites(database!);

	await expect(runtime.submit(request("send"))).rejects.toMatchObject({ errcode: SQLITE_READONLY });
	expect(client.calls).toHaveLength(0);
	await runtime.stop();
});

test("a Stop whose outbox write is refused by storage stays fail-closed", async () => {
	const { runtime, client } = await readyRuntimeWithClient();
	client.on("turn/interrupt", (params) => appliedReceipt(params));
	refuseWrites(database!);

	await expect(runtime.submit({ ...request("send"), kind: "interrupt" })).rejects.toMatchObject({
		errcode: SQLITE_READONLY,
	});
	expect(client.calls).toHaveLength(0);
	await runtime.stop();
});

test("an outbox bug stays a visible send failure with no request", async () => {
	const { runtime, client } = await readyRuntimeWithClient(() => "mutation-1");
	client.on("turn/start", (params) => appliedReceipt(params));
	await runtime.submit(request("send"));
	client.calls.length = 0;

	// The same id twice is the outbox's own validation refusing the record.
	const failure = await runtime.submit(request("send")).catch((error: unknown) => error);
	expect(failure).toBeInstanceOf(Error);
	expect(failure).not.toHaveProperty("errcode");
	expect(client.calls).toHaveLength(0);
	expect(await runtime.storage.getOutbox("mutation-1")).toBeDefined();
	await runtime.stop();
});

test("each enqueue gets a fresh mutation id", async () => {
	let nextId = 0;
	const runtime = new NativeMutationRuntime(openDatabase(), {
		createMutationId: () => `mutation-${++nextId}`,
	});
	await runtime.submit(request("queue"));
	await runtime.submit(request("queue"));

	const first = await runtime.storage.getOutbox("mutation-1");
	const second = await runtime.storage.getOutbox("mutation-2");
	expect(first?.intentSequence).toBe(1);
	expect(second?.intentSequence).toBe(2);
});

test("steer with a queue revision uses the drain route and preserves its fence", async () => {
	const runtime = new NativeMutationRuntime(openDatabase(), {
		createMutationId: () => "mutation-1",
	});
	await runtime.submit({ ...request("steer"), expectedQueueRevision: 7 });

	const queued = await runtime.storage.getOutbox("mutation-1");
	expect(queued).toMatchObject({
		instanceId: "instance-1",
		method: "turn/drainAsSteer",
		payload: {
			ref: "ref-1",
			expectedInstanceId: "instance-1",
			expectedQueueRevision: 7,
		},
	});
});

// A promote names its queued message and sends no input: the hub already
// holds it. Its ghost shows the queued text.
test("a promote can't be built without naming its queued entry", () => {
	// @ts-expect-error: a promote must name its queued entry, which the hub requires
	const promote: NativeMutationRequest = { ...request("steer"), kind: "promote" };
	expect(promote.kind).toBe("promote");
});

test("a promote names its queued entry and shows the queued text", async () => {
	const runtime = new NativeMutationRuntime(openDatabase(), {
		createMutationId: () => "mutation-1",
	});
	const display = [{ type: "text" as const, text: "check the logs" }];
	await runtime.submit({ ...request("steer"), kind: "promote", queueEntry: { index: 2, id: "queue_3" }, display });

	const queued = await runtime.storage.getOutbox("mutation-1");
	expect(queued?.method).toBe("turn/promoteQueuedAsSteer");
	expect(queued?.payload).toEqual({
		ref: "ref-1",
		expectedInstanceId: "instance-1",
		index: 2,
		expectedEntryId: "queue_3",
		clientMutationId: "mutation-1",
	});
	expect(queued?.optimisticDisplay).toEqual({ method: "turn/promoteQueuedAsSteer", input: display });
});

async function resumeIdentity(runtime: NativeMutationRuntime, from: string, to: string) {
	const client = new FakeClient("ready");
	client.on("thread/read", (params) =>
		readResponse(String(params.ref), String(params.ref) === from ? { resumeRequired: true } : {}),
	);
	client.on("thread/resume", () => readResponse(to));
	client.on("turn/start", appliedReceipt);
	runtime.registerTarget("hub-1", from, client);
	await runtime.start();
	await runtime.submit({ ...request("send"), targetRef: from });
	await runtime.settleTarget("hub-1", from, client, { mayResumeFenced: async () => true });
	await vi.waitFor(() => expect(client.calls.filter((call) => call.method === "turn/start")).toHaveLength(1));
}

test("a mounted identity subscriber follows a resume after database acquisition recovers", async () => {
	vi.resetModules();
	const { getNativeMutationRuntime: acquire, subscribeNativeIdentities: subscribe } = await import(
		"./nativeMutationRuntime"
	);
	let unavailable = true;
	expoSQLite.openDatabaseSync.mockImplementation(() => {
		if (unavailable) throw new Error("mutations database unavailable");
		return openDatabase() as never;
	});
	const changes: Array<{ hubId: string; from: string; to: string }> = [];
	const unsubscribe = subscribe((change) => changes.push(change));
	unavailable = false;
	const runtime = acquire();
	await resumeIdentity(runtime, "ref-1", "ref-2");
	expect(changes).toEqual([{ hubId: "hub-1", from: "ref-1", to: "ref-2" }]);
	unsubscribe();
	unsubscribe();
	await resumeIdentity(runtime, "ref-2", "ref-3");
	expect(changes).toEqual([{ hubId: "hub-1", from: "ref-1", to: "ref-2" }]);
	await runtime.stop();
});

test("unsubscribing while database acquisition is unavailable removes the waiting listener", async () => {
	vi.resetModules();
	const { getNativeMutationRuntime: acquire, subscribeNativeIdentities: subscribe } = await import(
		"./nativeMutationRuntime"
	);
	let unavailable = true;
	expoSQLite.openDatabaseSync.mockImplementation(() => {
		if (unavailable) throw new Error("mutations database unavailable");
		return openDatabase() as never;
	});
	const changes: Array<{ hubId: string; from: string; to: string }> = [];
	const unsubscribe = subscribe((change) => changes.push(change));
	unsubscribe();
	unsubscribe();
	unavailable = false;
	const runtime = acquire();
	await resumeIdentity(runtime, "ref-1", "ref-2");
	expect(changes).toEqual([]);
	await runtime.stop();
});

test("the process getter reuses one runtime and database handle across provider lifetimes", async () => {
	const injectedDatabase = openDatabase();
	expoSQLite.openDatabaseSync.mockReturnValue(injectedDatabase as never);

	const first = getNativeMutationRuntime();
	const second = getNativeMutationRuntime();

	expect(second).toBe(first);
	expect(expoSQLite.openDatabaseSync).toHaveBeenCalledTimes(1);
	await first.start();
	await first.stop();
	await first.start();
	await first.stop();
});

test("a timer setup failure rejects the first start and the retry re-arms exactly one timer", async () => {
	const { runtime, intervals, cleared, attempts } = timerRecordingRuntime((attempt) => attempt === 1);
	const client = new FakeClient("connecting");
	runtime.registerTarget("hub-1", "ref-1", client);
	// A "connecting" client gates every scan but startup, so the only
	// discovery that runs is the outbox's startup scan. It reads the target
	// refs before onDiscover, so counting that read counts startup scans.
	let targetRefReads = 0;
	const originalListTargetRefs = runtime.storage.listTargetRefs.bind(runtime.storage);
	runtime.storage.listTargetRefs = async () => {
		targetRefReads += 1;
		return originalListTargetRefs();
	};

	await expect(runtime.start()).rejects.toThrow("timer setup unavailable");
	// The retry runs with no intervening stop: the failed start must not have
	// latched, or this second start would return early and never re-arm.
	await runtime.start();
	await vi.waitFor(() => expect(targetRefReads).toBe(1));

	expect(attempts()).toBe(2);
	expect(intervals).toHaveLength(1);
	expect(cleared).toEqual([]);
	// Exactly one startup scan: the failed setup scheduled none and the retry
	// scheduled one. Settle the queue before pinning the count.
	await new Promise((resolve) => setTimeout(resolve, 0));
	expect(targetRefReads).toBe(1);

	await runtime.stop();
	// stop stays safe and idempotent after the retry.
	await runtime.stop();
	expect(cleared).toEqual([1]);
});

test("stop during an in-flight start still cancels the acquired timer", async () => {
	const { runtime, intervals, cleared } = timerRecordingRuntime();
	const client = new FakeClient("connecting");
	runtime.registerTarget("hub-1", "ref-1", client);

	// The outbox acquires the timer synchronously and the start only settles a
	// microtask later. A stop that lands before that settle must still release
	// the acquired timer, and the settled start must not re-mark the runtime
	// started after shutdown finished.
	const pending = runtime.start();
	await runtime.stop();
	await pending;

	expect(intervals).toHaveLength(1);
	expect(cleared).toEqual([1]);
	// The runtime really is stopped: a later start re-arms exactly one timer.
	await runtime.start();
	expect(intervals).toHaveLength(2);
	await runtime.stop();
	expect(cleared).toEqual([1, 2]);
});

test("a stale failed start cannot clear a newer successful start", async () => {
	const { runtime, intervals, cleared, attempts } = timerRecordingRuntime((attempt) => attempt === 1);
	const client = new FakeClient("connecting");
	runtime.registerTarget("hub-1", "ref-1", client);

	// The first start rejects in a microtask. Before that settles, a stop and a
	// successful restart run and acquire the timer. The stale rejection's
	// rollback must not clear the newer start's started state.
	const failing = runtime.start();
	const stopping = runtime.stop();
	const restarting = runtime.start();
	await failing.catch(() => undefined);
	await stopping;
	await restarting;

	expect(attempts()).toBe(2);
	expect(intervals).toHaveLength(1);
	// The runtime is still started, so this stop releases the acquired timer.
	await runtime.stop();
	expect(cleared).toEqual([1]);
});

test("a start racing a stop keeps the outbox it acquires", async () => {
	const { runtime, intervals, cleared } = timerRecordingRuntime();
	const client = new FakeClient("connecting");
	runtime.registerTarget("hub-1", "ref-1", client);
	await runtime.start();

	// A start that begins while a stop is in flight owns the outbox it
	// acquires: the stop may release only what the earlier start acquired,
	// never the newer start's, or the runtime reports itself started over an
	// outbox whose timer and listeners are gone.
	const stopping = runtime.stop();
	const restarting = runtime.start();
	await stopping;
	await restarting;

	expect(intervals).toHaveLength(2);
	expect(cleared).toEqual([1]);
	await runtime.stop();
	expect(cleared).toEqual([1, 2]);
});

test("a concurrent start shares a failing attempt's rejection", async () => {
	const { runtime, intervals, cleared } = timerRecordingRuntime((attempt) => attempt === 1);
	const client = new FakeClient("connecting");
	runtime.registerTarget("hub-1", "ref-1", client);

	// Both calls run before the first attempt settles. They must share the one
	// attempt: the failure rejects both callers rather than telling one the
	// runtime started while the rollback leaves it stopped.
	const first = runtime.start();
	const second = runtime.start();
	await expect(first).rejects.toThrow("timer setup unavailable");
	await expect(second).rejects.toThrow("timer setup unavailable");

	// The runtime stays retryable: a fresh start re-arms exactly one timer.
	await runtime.start();
	expect(intervals).toHaveLength(1);
	await runtime.stop();
	expect(cleared).toEqual([1]);
});

test("a failed outbox setup unwinds its listeners and channel, and the retry re-arms once", async () => {
	const storage = new MutationOutboxSQLite(openDatabase(), {
		createMutationId: () => "mutation-1",
		now: () => 1,
	});
	let channelAdds = 0;
	let channelRemoves = 0;
	let channelCloses = 0;
	const channel: MutationOutboxChannel = {
		postMessage: () => undefined,
		close: () => {
			channelCloses += 1;
		},
		addEventListener: (_type: string, _listener: (event: unknown) => void) => {
			channelAdds += 1;
		},
		removeEventListener: (_type: string, _listener: (event: unknown) => void) => {
			channelRemoves += 1;
		},
	};
	let lifecycleAdds = 0;
	let lifecycleRemoves = 0;
	const lifecycle: MutationLifecycleTarget = {
		addEventListener: (_type: string, _listener: () => void) => {
			lifecycleAdds += 1;
		},
		removeEventListener: (_type: string, _listener: () => void) => {
			lifecycleRemoves += 1;
		},
	};
	const intervals: Array<() => void> = [];
	const cleared: number[] = [];
	let setupAttempts = 0;
	const discoveries: string[] = [];
	const outbox = new MutationOutbox(storage, {
		getClient: () => undefined,
		onDiscover: (_targetRefs, reason) => {
			discoveries.push(reason);
		},
		createBroadcastChannel: () => channel,
		lifecycleWindow: lifecycle,
		setInterval: (callback) => {
			setupAttempts += 1;
			if (setupAttempts === 1) throw new Error("timer setup unavailable");
			intervals.push(callback);
			return intervals.length;
		},
		clearInterval: (intervalId) => cleared.push(intervalId),
	});

	await expect(outbox.start()).rejects.toThrow("timer setup unavailable");
	// The rejected setup unwound the channel and both lifecycle listeners it
	// had already added, so nothing is left live behind it.
	expect(channelAdds).toBe(1);
	expect(channelRemoves).toBe(1);
	expect(channelCloses).toBe(1);
	expect(lifecycleAdds).toBe(2);
	expect(lifecycleRemoves).toBe(2);

	await outbox.start();
	await vi.waitFor(() => expect(discoveries).toEqual(["startup"]));
	expect(setupAttempts).toBe(2);
	expect(intervals).toHaveLength(1);
	expect(channelAdds).toBe(2);
	expect(channelRemoves).toBe(1);
	expect(channelCloses).toBe(1);
	expect(lifecycleAdds).toBe(4);
	expect(lifecycleRemoves).toBe(2);
	// Net live listeners are exactly the successful setup's - no duplicates.
	expect(channelAdds - channelRemoves).toBe(1);
	expect(lifecycleAdds - lifecycleRemoves).toBe(2);

	await outbox.stop();
	// stop stays safe and idempotent after the retry.
	await outbox.stop();
	expect(channelRemoves).toBe(2);
	expect(channelCloses).toBe(2);
	expect(lifecycleRemoves).toBe(4);
	expect(cleared).toEqual([1]);
});

test("a screen above its session releases the session's blocked target without taking the subscription", async () => {
	const runtime = new NativeMutationRuntime(openDatabase(), { createMutationId: () => "mutation-1" });
	const client = new FakeClient("ready");
	client.on("turn/start", appliedReceipt);
	client.on("thread/read", () => readResponse("ref-1"));
	await registerAndStart(runtime, client);
	await runtime.submit(request("send"));
	expect(client.calls.filter((call) => call.method === "turn/start")).toHaveLength(0);

	await expect(runtime.settleTarget("hub-1", "ref-1", client)).resolves.toBe("reconciled");

	expect(client.calls.find((call) => call.method === "thread/read")?.params).toEqual({
		ref: "ref-1",
		includeTurns: true,
		itemsView: "fragment",
		itemLimit: 40,
	});
	await vi.waitFor(() => expect(client.calls.filter((call) => call.method === "turn/start")).toHaveLength(1));
	await runtime.stop();
});

test("settling leaves an open target alone and refuses a target it can't read for", async () => {
	const runtime = new NativeMutationRuntime(openDatabase(), { createMutationId: () => "mutation-1" });
	const client = new FakeClient("ready");
	await registerAndStart(runtime, client);
	const lease = runtime.beginAuthoritativeRead("hub-1", "ref-1", client);
	expect(lease).toBeDefined();
	await runtime.reconcileAuthoritativeRead(lease!, readResponse("ref-1"));

	await expect(runtime.settleTarget("hub-1", "ref-1", client)).resolves.toBe("open");
	await expect(runtime.settleTarget("hub-1", "ref-2", client)).resolves.toBe("unregistered");
	runtime.registerTarget("hub-1", "ref-3", client);
	await expect(runtime.settleTarget("hub-1", "ref-3", new FakeClient("ready"))).resolves.toBe("blocked");
	expect(client.calls.filter((call) => call.method === "thread/read")).toHaveLength(0);
	await runtime.stop();
});

test("a settling read that fails leaves the target blocked, sends nothing and asks to be tried again", async () => {
	const runtime = new NativeMutationRuntime(openDatabase(), { createMutationId: () => "mutation-1" });
	const client = new FakeClient("ready");
	client.on("turn/start", appliedReceipt);
	client.on("thread/read", () => Promise.reject(new Error("offline")));
	await registerAndStart(runtime, client);
	await runtime.submit(request("send"));

	await expect(runtime.settleTarget("hub-1", "ref-1", client)).resolves.toBe("retry");

	expect(client.calls.filter((call) => call.method === "turn/start")).toHaveLength(0);
	await runtime.stop();
});

// No later read can send or settle what the phone holds for a session that is
// gone, so its messages go back to the person instead of waiting for ever.
test.each([
	["was deleted", new WireError("deleted", -32011, { mutationOutcome: "targetDeleted", retryDisposition: "none" })],
	[
		"is not known to the hub",
		new WireError("thread not found: thread-1", -32014, { evenerErrorInfo: "sessionUnavailable" }),
	],
])("a settling read of a session that %s gives its messages back", async (_what, refusal) => {
	let next = 0;
	const runtime = new NativeMutationRuntime(openDatabase(), { createMutationId: () => `mutation-${(next += 1)}` });
	const client = new FakeClient("ready");
	client.on("thread/read", () => readResponse("ref-1"));
	client.on("turn/start", appliedReceipt);
	await registerAndStart(runtime, client);
	const key = nativeMutationTargetKey("hub-1", "ref-1");
	const other = nativeMutationTargetKey("hub-1", "ref-2");
	// One the hub accepted and no read has shown yet, one without an answer, one
	// still to send, and another session's.
	await runtime.settleTarget("hub-1", "ref-1", client);
	await runtime.submit(request("send"));
	await vi.waitFor(async () => expect(await runtime.storage.listOptimistic(key)).toHaveLength(1));
	runtime.beginAuthoritativeRead("hub-1", "ref-1", client);
	await runtime.submit(request("send"));
	await runtime.storage.markAttempted("mutation-2");
	await runtime.storage.markUnknown("mutation-2", "blockedUnknown");
	await runtime.submit(request("queue"));
	await runtime.submit({ ...request("send"), targetRef: "ref-2" });
	client.on("thread/read", () => Promise.reject(refusal));
	const changed: (readonly string[])[] = [];
	runtime.subscribeStorage((keys) => changed.push(keys));

	await expect(runtime.settleTarget("hub-1", "ref-1", client)).resolves.toBe("blocked");

	expect(await runtime.storage.listOutbox(key)).toEqual([]);
	expect(await runtime.storage.listOptimistic(key)).toEqual([]);
	const back = await runtime.storage.listRecovery(key);
	expect(back.map((row) => [row.clientMutationId, row.recoveryKind])).toEqual([
		["mutation-1", "orphaned"],
		["mutation-2", "orphaned"],
		["mutation-3", "orphaned"],
	]);
	expect(changed.flat()).toContain(key);
	expect(await runtime.storage.listOutbox(other)).toHaveLength(1);
	await runtime.stop();
});

test("remembers what this phone submitted to each target, the most recent hundred", async () => {
	let next = 0;
	const runtime = new NativeMutationRuntime(openDatabase(), { createMutationId: () => `mutation-${(next += 1)}` });
	const client = new FakeClient("ready");
	await registerAndStart(runtime, client);
	for (let index = 0; index < 101; index += 1) await runtime.submit(request("queue"));
	const submitted = runtime.submittedHere(nativeMutationTargetKey("hub-1", "ref-1"));
	expect(submitted.size).toBe(100);
	expect(submitted.has("mutation-1")).toBe(false);
	expect(submitted.has("mutation-101")).toBe(true);
	expect(runtime.submittedHere(nativeMutationTargetKey("hub-1", "ref-other")).size).toBe(0);
	await runtime.stop();
});

test("keeps what it submitted across a reconnect, and forgets the targets it wrote to longest ago", async () => {
	let next = 0;
	const runtime = new NativeMutationRuntime(openDatabase(), { createMutationId: () => `mutation-${(next += 1)}` });
	const client = new FakeClient("ready");
	const release = runtime.registerTarget("hub-1", "ref-0", client);
	await runtime.start();
	const submitTo = async (ref: string) => runtime.submit({ ...request("queue"), targetRef: ref });
	await submitTo("ref-0");
	// A reconnect re-registers the target: what was sent just before still
	// counts as this phone's.
	release();
	runtime.registerTarget("hub-1", "ref-0", client);
	expect(runtime.submittedHere(nativeMutationTargetKey("hub-1", "ref-0")).size).toBe(1);
	for (let index = 1; index <= 50; index += 1) {
		runtime.registerTarget("hub-1", `ref-${index}`, client);
		await submitTo(`ref-${index}`);
	}
	expect(runtime.submittedHere(nativeMutationTargetKey("hub-1", "ref-0")).size).toBe(0);
	expect(runtime.submittedHere(nativeMutationTargetKey("hub-1", "ref-50")).size).toBe(1);
	await runtime.stop();
});

test("hands out what it submitted as a copy that later submissions don't change", async () => {
	let next = 0;
	const runtime = new NativeMutationRuntime(openDatabase(), { createMutationId: () => `mutation-${(next += 1)}` });
	await registerAndStart(runtime, new FakeClient("ready"));
	await runtime.submit(request("queue"));
	const earlier = runtime.submittedHere(nativeMutationTargetKey("hub-1", "ref-1"));
	await runtime.submit(request("queue"));
	expect([...earlier.keys()]).toEqual(["mutation-1"]);
	await runtime.stop();
});

// The stuck-sending regression: a send's receipt carries "pending", so the
// phone keeps an accepted optimistic record until an authoritative read names
// its id. The daemon drops a start from its pending projection the moment the
// turn is incorporated, so once that turn's user item leaves a bounded read's
// window nothing would name the id again - and the composer showed the message
// as still sending with no action available.
test("an authoritative read retires an accepted record it cannot name", async () => {
	const runtime = new NativeMutationRuntime(openDatabase(), {
		createMutationId: () => "mutation-1",
		now: () => 100,
	});
	const client = new FakeClient("ready");
	client.on("turn/start", appliedReceipt);
	await registerAndStart(runtime, client);
	await runtime.submit(request("send"));
	const lease = runtime.beginAuthoritativeRead("hub-1", "ref-1", client);
	await runtime.reconcileAuthoritativeRead(lease!, readResponse("ref-1"));
	await vi.waitFor(async () => {
		expect(await runtime.storage.getOptimistic("mutation-1")).toMatchObject({ state: "accepted" });
	});
	const targetKey = nativeMutationTargetKey("hub-1", "ref-1");
	const changes: string[][] = [];
	const unsubscribe = runtime.subscribeStorage((targetRefs) => changes.push([...targetRefs]));

	// A later authoritative read whose window no longer holds the send's item:
	// the id is absent from the complete projection, so the record retires.
	const nextLease = runtime.beginAuthoritativeRead("hub-1", "ref-1", client);
	await runtime.reconcileAuthoritativeRead(nextLease!, readResponse("ref-1"));

	expect(await runtime.storage.getOptimistic("mutation-1")).toBeUndefined();
	expect(changes).toEqual([[targetKey]]);
	unsubscribe();
	await runtime.stop();
});

test("a non-authoritative read never retires an accepted record", async () => {
	const runtime = new NativeMutationRuntime(openDatabase(), {
		createMutationId: () => "mutation-1",
		now: () => 100,
	});
	const client = new FakeClient("ready");
	client.on("turn/start", appliedReceipt);
	await registerAndStart(runtime, client);
	await runtime.submit(request("send"));
	const opening = runtime.beginAuthoritativeRead("hub-1", "ref-1", client);
	await runtime.reconcileAuthoritativeRead(opening!, readResponse("ref-1"));
	await vi.waitFor(async () => {
		expect(await runtime.storage.getOptimistic("mutation-1")).toMatchObject({ state: "accepted" });
	});

	const reconnect = runtime.beginAuthoritativeRead("hub-1", "ref-1", client);
	await runtime.reconcileAuthoritativeRead(reconnect!, readResponse("ref-1", { authoritative: false }));

	expect(await runtime.storage.getOptimistic("mutation-1")).toMatchObject({ state: "accepted" });
	await runtime.stop();
});

// Another client cleared the conversation and its daemon ended. The hub shows the
// replacement from its saved record, which can't say what the old session still
// held. A view that only stands in for a failed live read proves nothing.
test.each([
	{ shown: "the replacement", session: 2, fallbackReason: undefined, kept: false },
	{ shown: "the replacement in place of a live read", session: 2, fallbackReason: "live", kept: true },
	{ shown: "the session that accepted it", session: 1, fallbackReason: undefined, kept: true },
])("a saved read of $shown decides an accepted record", async ({ session, fallbackReason, kept }) => {
	const runtime = new NativeMutationRuntime(openDatabase(), { createMutationId: () => "mutation-1", now: () => 100 });
	const client = new FakeClient("ready");
	client.on("turn/start", appliedReceipt);
	await registerAndStart(runtime, client);
	await runtime.submit(request("send"));
	const opening = runtime.beginAuthoritativeRead("hub-1", "ref-1", client);
	await runtime.reconcileAuthoritativeRead(opening!, readResponse("ref-1"));
	await vi.waitFor(async () => {
		expect(await runtime.storage.getOptimistic("mutation-1")).toMatchObject({ state: "accepted" });
	});

	const lease = runtime.beginAuthoritativeRead("hub-1", "ref-1", client);
	const saved = readResponse("ref-1", { authoritative: false, status: "notLoaded", threadId: `thread-${session}` });
	saved.thread.evener.instanceId = `instance-${session}`;
	await runtime.reconcileAuthoritativeRead(lease!, {
		...saved,
		servedFrom: "saved-index",
		...(fallbackReason === undefined ? {} : { fallbackReason }),
	} as ThreadReadResponse);

	expect((await runtime.storage.getOptimistic("mutation-1")) !== undefined).toBe(kept);
	await runtime.stop();
});

test("a live frame naming a sent id retires its accepted record", async () => {
	const runtime = new NativeMutationRuntime(openDatabase(), {
		createMutationId: () => "mutation-1",
	});
	const client = new FakeClient("ready");
	client.on("turn/start", appliedReceipt);
	await registerAndStart(runtime, client);
	await runtime.submit(request("send"));
	const lease = runtime.beginAuthoritativeRead("hub-1", "ref-1", client);
	await runtime.reconcileAuthoritativeRead(lease!, readResponse("ref-1"));
	await vi.waitFor(async () => {
		expect(await runtime.storage.getOptimistic("mutation-1")).toMatchObject({ state: "accepted" });
	});

	await runtime.settleIdentities(["mutation-1"]);

	expect(await runtime.storage.getOptimistic("mutation-1")).toBeUndefined();
	await runtime.stop();
});

test("a live frame naming another mutation leaves this record alone", async () => {
	const runtime = new NativeMutationRuntime(openDatabase(), {
		createMutationId: () => "mutation-1",
	});
	const client = new FakeClient("ready");
	client.on("turn/start", appliedReceipt);
	await registerAndStart(runtime, client);
	await runtime.submit(request("send"));
	const lease = runtime.beginAuthoritativeRead("hub-1", "ref-1", client);
	await runtime.reconcileAuthoritativeRead(lease!, readResponse("ref-1"));
	await vi.waitFor(async () => {
		expect(await runtime.storage.getOptimistic("mutation-1")).toMatchObject({ state: "accepted" });
	});

	await runtime.settleIdentities(["mutation-other"]);

	expect(await runtime.storage.getOptimistic("mutation-1")).toMatchObject({ state: "accepted" });
	await runtime.stop();
});

test("a parked message cannot implicitly reconnect a saved harness", async () => {
	const runtime = new NativeMutationRuntime(openDatabase(), { createMutationId: () => "mutation-1" });
	const client = new FakeClient("ready");
	const saved = readResponse("ref-1", { resumeRequired: true });
	saved.thread.evener.harness = "pi";
	client.on("thread/read", () => saved);
	await registerAndStart(runtime, client);
	try {
		await runtime.submit(request("send"));
		expect(await runtime.settleTarget("hub-1", "ref-1", client, { mayResumeFenced: async () => true })).toBe("blocked");
		expect(client.calls.filter((call) => call.method === "thread/resume" || call.method === "turn/start")).toEqual([]);
	} finally {
		await runtime.stop();
	}
});
