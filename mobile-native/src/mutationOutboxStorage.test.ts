// Persistence assertions inspect raw SQLite rows where the stored encoding is
// the contract; read assertions go through the storage port's public methods.
//
// The web IndexedDB adapter's conformance tests are the behavioral oracle;
// this suite exercises the same contracts against node:sqlite's real engine,
// since expo-sqlite is unavailable outside a device or simulator.
import { mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { afterEach, beforeEach, expect, test, vi } from "vitest";
import { MutationOutbox, type MutationIntent } from "@evener/appwire-client/state/mutation";
import { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { MutationOutboxSQLite, type Row } from "./mutationOutboxStorage";
import type { SqliteSync } from "./sqliteSync";
import { openSqliteSyncDouble, type SqliteDoubleDatabase } from "./sqliteSync.testkit";

// The default id source is expo-crypto's synchronous randomUUID/getRandomValues,
// mocked so this suite proves the adapter never dereferences a bare Web Crypto
// global that React Native does not guarantee.
let expoCryptoCalls = 0;
vi.mock("expo-crypto", () => ({
	randomUUID: () => `expo-crypto-${++expoCryptoCalls}`,
	getRandomValues: (array: Uint8Array) => array,
}));

let directory: string;
let database: SqliteDoubleDatabase;
let port: SqliteSync;
let storage: MutationOutboxSQLite;

function openStorage() {
	let next = 0;
	storage = new MutationOutboxSQLite(port, {
		createMutationId: () => `mutation-${++next}`,
		now: () => 1234,
	});
}

function rawRow(table: string, clientMutationId: string): Row | undefined {
	return (
		(database.prepare(`SELECT * FROM ${table} WHERE client_mutation_id = ?`).get(clientMutationId) as
			| Row
			| undefined) ?? undefined
	);
}

beforeEach(() => {
	directory = mkdtempSync(join(tmpdir(), "evener-mutation-outbox-"));
	const opened = openSqliteSyncDouble(join(directory, "outbox.sqlite"));
	database = opened.database;
	port = opened.port;
	openStorage();
});

afterEach(() => {
	database.close();
	rmSync(directory, { recursive: true, force: true });
});

const TARGET = "local:thread-1";

function intent(text: string, targetRef = TARGET): MutationIntent {
	return {
		targetRef,
		threadId: "thread-1",
		method: "turn/queue",
		payload: { ref: targetRef, input: [{ type: "text", text }] },
		attachments: [],
		optimisticDisplay: { text },
	};
}

function interruptIntent(targetRef = TARGET): MutationIntent {
	return {
		targetRef,
		method: "turn/interrupt",
		payload: { ref: targetRef },
		attachments: [],
		optimisticDisplay: { method: "turn/interrupt" },
	};
}

function noteIntent(note: string, targetRef = TARGET): MutationIntent {
	return {
		targetRef,
		threadId: "thread-1",
		method: "notes/human/set",
		payload: { ref: targetRef, expectedInstanceId: "instance-1", note },
		attachments: [],
		optimisticDisplay: null,
	};
}

test("asking whether storage accepts a write follows the engine and saves nothing", async () => {
	expect(storage.acceptsWrites()).toBe(true);
	database.exec("PRAGMA query_only = ON");
	expect(storage.acceptsWrites()).toBe(false);
	database.exec("PRAGMA query_only = OFF");
	expect(storage.acceptsWrites()).toBe(true);
	expect(await storage.listRetainedConsumed()).toEqual([]);
});

// Oracle: "reload restores the complete persisted intent" (mutationOutbox.test.ts:105).
test("enqueueIntent persists a submitting record with the full intent", async () => {
	const persisted = await storage.enqueueIntent(intent("survive reload"));
	expect(persisted).toEqual({
		version: 1,
		clientMutationId: "mutation-1",
		originClientId: undefined,
		targetRef: TARGET,
		threadId: "thread-1",
		intentSequence: 1,
		createdAt: 1234,
		method: "turn/queue",
		// The dispatcher sends this payload verbatim as the RPC params, and every
		// retry-safe method requires clientMutationId on it for the daemon's own
		// correlation. Oracle: "reload restores the complete persisted intent"
		// asserts the same payload.clientMutationId (mutationOutbox.test.ts:105).
		payload: { ref: TARGET, input: [{ type: "text", text: "survive reload" }], clientMutationId: "mutation-1" },
		attachments: [],
		optimisticDisplay: { text: "survive reload" },
		state: "submitting",
		attempted: false,
		// The enqueue barrier's own epoch read, stored for the refusal
		// rollback's stop fence. Oracle: "reload restores the complete
		// persisted intent" asserts the same field (mutationOutbox.test.ts).
		stopEpochAtEnqueue: 0,
	});
	const row = rawRow("mutation_outbox", "mutation-1");
	expect(row).toMatchObject({ state: "submitting", attempted: 0, intent_sequence: 1 });
});

// #4342 (round-5 review): the enqueue capture must survive the row plumbing,
// not just the returned record - a fresh adapter reading the same database
// sees the captured epoch, or a row submitted after any Stop reads as
// captured-at-zero and its first refusal wrongly re-cancels it.
test("the enqueue stop-epoch capture persists through the row plumbing", async () => {
	await storage.enqueueInterruptAndCancel(interruptIntent());
	const message = await storage.enqueueIntent(intent("sent after the stop"));
	expect(rawRow("mutation_outbox", message.clientMutationId)?.stop_epoch_at_enqueue).toBe(1);
	expect((await storage.getOutbox(message.clientMutationId))?.stopEpochAtEnqueue).toBe(1);
});

// #4342 (round-6 review): the capture column is part of the shared insert
// shape, so an upgrade must add it to every record table - a database from
// the previous schema settles no receipts and transfers no recovery rows
// otherwise, because those writes share the insert.
test("an upgrade from the previous schema settles receipts and transfers recovery", async () => {
	// Simulate the previous schema: the shared insert shape's column is
	// absent from every record table.
	for (const table of ["mutation_outbox", "mutation_optimistic", "mutation_recovery"]) {
		const columns = database.prepare(`PRAGMA table_info(${table})`).all() as { name: string }[];
		if (columns.some((column) => column.name === "stop_epoch_at_enqueue")) {
			database.prepare(`ALTER TABLE ${table} DROP COLUMN stop_epoch_at_enqueue`).run();
		}
	}

	// The reopened adapter runs the upgrade, and every shared-shape table
	// must accept writes again.
	openStorage();
	const upgradedColumns = database.prepare("PRAGMA table_info(mutation_optimistic)").all() as { name: string }[];
	expect(upgradedColumns.some((column) => column.name === "stop_epoch_at_enqueue")).toBe(true);
	const record = await storage.enqueueIntent({
		...intent("upgraded row"),
		// The real turn/queue display shape, the one carriesOptimisticInput
		// accepts: without input, a pending receipt retires the row without
		// writing the optimistic INSERT this test needs to exercise.
		optimisticDisplay: { input: [{ type: "text", text: "upgraded row" }] },
	});
	// A pending receipt with a display to carry is the write the previous
	// schema could not accept: the accepted optimistic row.
	await expect(storage.settleReceipt(record.clientMutationId, "pending")).resolves.toBe(true);
	expect(rawRow("mutation_optimistic", record.clientMutationId)).toBeDefined();
	const second = await storage.enqueueIntent(intent("to recover"));
	await expect(
		storage.transferToRecovery(second.clientMutationId, "rejected", "turn is not active"),
	).resolves.toBeTruthy();
	expect(rawRow("mutation_recovery", second.clientMutationId)).toBeDefined();
});

// #4342 (round-8 review): the migration column restores as DEFAULT 0, so a
// pre-capture row born after a historical Stop reads zero against a nonzero
// epoch once the upgrade has run. Its first refusal must stay transient -
// the mark initializes the capture from the epoch the row's own survival
// proves it was born at - instead of fence-canceling against the Stop that
// predates it.
test("an upgraded pre-capture row's first refusal after a historical Stop stays transient", async () => {
	const stopped = await storage.enqueueInterruptAndCancel({
		...intent("stop once"),
		method: "turn/interrupt",
		payload: { ref: TARGET },
		optimisticDisplay: { method: "turn/interrupt" },
	});
	const preCapture = await storage.enqueueIntent(intent("born before the upgrade"));

	// The previous schema's row: the capture column's absence, then the
	// upgrade restoring it as DEFAULT 0 over the same row.
	database.prepare("ALTER TABLE mutation_outbox DROP COLUMN stop_epoch_at_enqueue").run();
	openStorage();
	expect((await storage.getOutbox(preCapture.clientMutationId))?.stopEpochAtEnqueue).toBe(0);

	await expect(storage.markAttempted(preCapture.clientMutationId)).resolves.toBe(true);
	await expect(storage.unmarkAttempted(preCapture.clientMutationId)).resolves.toBe(true);
	const restored = await storage.getOutbox(preCapture.clientMutationId);
	expect(restored).toMatchObject({ state: "submitting", attempted: false });
	// The interrupt row carried the same zero after the upgrade: it
	// redelivers too, instead of fence-canceling its own Stop.
	await expect(storage.markAttempted(stopped.clientMutationId)).resolves.toBe(true);
	await expect(storage.unmarkAttempted(stopped.clientMutationId)).resolves.toBe(true);
	expect((await storage.getOutbox(stopped.clientMutationId))?.state).toBe("submitting");
});

// #4342 (round-5 review): an explicit release is the user deliberately
// sending after a Stop (§4's exemption), so it re-authorizes the row past
// the Stop its fence captured: the release refreshes the capture to the
// current epoch, and the row's next refusal redelivers instead of
// re-canceling.
test("an explicit release re-authorizes a Stop-interrupted row past its captured Stop", async () => {
	const row = await storage.enqueueIntent(intent("refused while stopped"));
	await storage.markAttempted(row.clientMutationId);
	await storage.enqueueInterruptAndCancel(interruptIntent());
	expect(await storage.unmarkAttempted(row.clientMutationId)).toBe(false);
	expect((await storage.getOutbox(row.clientMutationId))?.state).toBe("canceled");

	// The Retry press's barrier is the post-Stop epoch; the release passes it.
	expect(await storage.releaseCanceled(row.clientMutationId, TARGET, { stopEpoch: 1 })).toBe(true);

	// The released row's next refusal must not see the historical Stop again.
	await storage.markAttempted(row.clientMutationId);
	expect(await storage.unmarkAttempted(row.clientMutationId)).toBe(true);
	expect((await storage.getOutbox(row.clientMutationId))?.state).toBe("submitting");
	// And without another user action, the ordinary drive settles it.
	await storage.markAttempted(row.clientMutationId);
	expect(await storage.settleReceipt(row.clientMutationId, "reflected")).toBe(true);
	expect(await storage.getOutbox(row.clientMutationId)).toBeUndefined();
});

// RoboRev PR #1873 Medium, the fresh review: MutationIntent.instanceId - the
// fused fencing identity the web's identity fix (4059723ab4) added, where
// every durable row carries its enqueue-time instance and the cleanup fences
// instanceId ?? threadId - was dropped by the SQLite adapter: no column, no
// row conversion, no insert value. A reload (the row read back through
// fromRow) or a state transition lost the identity, so a native row fell
// back to its threadId even when the enqueue had captured the real instance.
test("instanceId round-trips through a reload and the recovery handoff", async () => {
	const record = await storage.enqueueIntent({ ...intent("fenced instance"), instanceId: "instance-at-click" });
	// The durable row carries the column the reload reads.
	expect(rawRow("mutation_outbox", record.clientMutationId)).toMatchObject({ instance_id: "instance-at-click" });

	// A fresh adapter over the same database - what an app restart is - reads
	// the identity back through the row conversion.
	openStorage();
	await expect(storage.getOutbox(record.clientMutationId)).resolves.toMatchObject({
		instanceId: "instance-at-click",
	});

	// The recovery handoff spreads the record it read, so the identity rides
	// the transition instead of falling back to the thread id.
	const recovery = await storage.transferToRecovery(record.clientMutationId, "rejected", "turn is not active");
	expect(recovery).toMatchObject({ instanceId: "instance-at-click" });
	expect(rawRow("mutation_recovery", record.clientMutationId)).toMatchObject({ instance_id: "instance-at-click" });
});

test("retained consumed ids dedupe, survive a reload, and retire when cleared", async () => {
	await storage.retainConsumed(["consumed-1", "consumed-2", "consumed-1"]);
	await expect(storage.listRetainedConsumed()).resolves.toEqual(["consumed-1", "consumed-2"]);

	// A fresh adapter over the same database - what an app restart is - reads
	// the ids back: the record, not the process, is the memory (#4674).
	openStorage();
	await expect(storage.listRetainedConsumed()).resolves.toEqual(["consumed-1", "consumed-2"]);

	await storage.clearRetainedConsumed(["consumed-1"]);
	await expect(storage.listRetainedConsumed()).resolves.toEqual(["consumed-2"]);
	await storage.clearRetainedConsumed(["consumed-2"]);
	await expect(storage.listRetainedConsumed()).resolves.toEqual([]);
});

test("enqueueIntent persists an absent optimistic display as JSON null and reads it as undefined", async () => {
	const record = await storage.enqueueIntent({
		...intent("without an optimistic display"),
		optimisticDisplay: undefined,
	});

	expect(rawRow("mutation_outbox", record.clientMutationId)).toMatchObject({ optimistic_display: "null" });
	await expect(storage.getOutbox(record.clientMutationId)).resolves.toMatchObject({ optimisticDisplay: undefined });
	await expect(storage.settleReceipt(record.clientMutationId, "pending")).resolves.toBe(true);
	expect(rawRow("mutation_outbox", record.clientMutationId)).toBeUndefined();
	expect(rawRow("mutation_optimistic", record.clientMutationId)).toBeUndefined();
});

test("enqueueIntent persists attachments, composer text, and the submitting client identity", async () => {
	const identifiedStorage = new MutationOutboxSQLite(port, {
		createMutationId: () => "identified-mutation",
		now: () => 1234,
		getOwnClientId: () => "client-one",
	});
	const attachment = {
		presentationId: "presentation-1",
		marker: 1,
		name: "photo.png",
		mediaType: "image/png",
	};

	const record = await identifiedStorage.enqueueIntent({
		...intent("with attachment"),
		attachments: [attachment],
		composerText: "with attachment [image 1]",
	});

	expect(record).toMatchObject({
		attachments: [attachment],
		composerText: "with attachment [image 1]",
		originClientId: "client-one",
	});
	await expect(identifiedStorage.getOutbox(record.clientMutationId)).resolves.toMatchObject({
		attachments: [attachment],
		composerText: "with attachment [image 1]",
		originClientId: "client-one",
	});
});

test("enqueueIntent rejects an empty or whitespace targetRef before allocating a sequence", async () => {
	await expect(storage.enqueueIntent(intent("no target", "   "))).rejects.toThrow("targetRef is required");
	expect(database.prepare("SELECT * FROM mutation_sequence WHERE target_ref = ?").get("   ")).toBeUndefined();
	expect(database.prepare("SELECT * FROM mutation_outbox").all()).toEqual([]);
});

// Oracle: enqueueIntent uses IndexedDB's `add`, which throws on a duplicate
// key rather than silently keeping the old record. A collision here (a
// repeating id generator, the package's documented insecure fallback) must
// reject outright and roll back the sequence it just allocated - not
// advance the sequence while quietly leaving the first payload in place.
test("enqueueIntent rejects a duplicate clientMutationId and rolls back its sequence allocation", async () => {
	const collidingIdStorage = new MutationOutboxSQLite(port, {
		createMutationId: () => "mutation-collide",
		now: () => 1234,
	});
	const first = await collidingIdStorage.enqueueIntent(intent("first payload"));
	await expect(collidingIdStorage.enqueueIntent(intent("second payload", "local:b"))).rejects.toThrow();

	expect(database.prepare("SELECT * FROM mutation_sequence WHERE target_ref = ?").get("local:b")).toBeUndefined();
	expect(rawRow("mutation_outbox", first.clientMutationId)).toMatchObject({
		payload: JSON.stringify({
			ref: TARGET,
			input: [{ type: "text", text: "first payload" }],
			clientMutationId: "mutation-collide",
		}),
	});
});

// #1957: the uniqueness invariant is cross-store, not table-local. The outbox
// INSERT above rejects a collision within the outbox, but a record that has
// moved on to optimistic or recovery still owns its clientMutationId - a later
// enqueue that generates the same id must reject too, or the next settlement
// (settleReceipt/settleApplied keyed on the id) would treat the two active
// records as one mutation and retire the older one.
test("enqueueIntent rejects a clientMutationId already held by the optimistic store and rolls back its sequence allocation", async () => {
	const colliding = new MutationOutboxSQLite(port, {
		createMutationId: () => "mutation-shared",
		now: () => 1234,
	});
	const accepted = await colliding.enqueueIntent({
		...intent("accepted elsewhere"),
		optimisticDisplay: { input: [{ type: "text", text: "accepted elsewhere" }] },
	});
	await expect(colliding.settleReceipt(accepted.clientMutationId, "pending")).resolves.toBe(true);
	expect(rawRow("mutation_optimistic", "mutation-shared")).toBeDefined();

	await expect(colliding.enqueueIntent(intent("collides with the accepted record", "local:b"))).rejects.toThrow();

	// The older accepted record survives untouched, the colliding enqueue left
	// nothing behind, and the sequence it allocated rolled back with it.
	expect(rawRow("mutation_optimistic", "mutation-shared")).toBeDefined();
	expect(database.prepare("SELECT * FROM mutation_outbox WHERE target_ref = ?").all("local:b")).toHaveLength(0);
	expect(database.prepare("SELECT * FROM mutation_sequence WHERE target_ref = ?").get("local:b")).toBeUndefined();
});

test("enqueueIntent rejects a clientMutationId already held by the recovery store and rolls back its sequence allocation", async () => {
	const colliding = new MutationOutboxSQLite(port, {
		createMutationId: () => "mutation-shared",
		now: () => 1234,
	});
	const refused = await colliding.enqueueIntent(intent("refused elsewhere"));
	await colliding.transferToRecovery(refused.clientMutationId, "rejected", "turn is not active");
	expect(rawRow("mutation_recovery", "mutation-shared")).toBeDefined();

	await expect(colliding.enqueueIntent(intent("collides with the recovery record", "local:b"))).rejects.toThrow();

	expect(rawRow("mutation_recovery", "mutation-shared")).toMatchObject({ recovery_kind: "rejected" });
	expect(database.prepare("SELECT * FROM mutation_outbox WHERE target_ref = ?").all("local:b")).toHaveLength(0);
	expect(database.prepare("SELECT * FROM mutation_sequence WHERE target_ref = ?").get("local:b")).toBeUndefined();
});

// Oracle: the cross-store uniqueness contract extends to the retained
// consumed ids (#4674). A retained id whose clear failed is still spoken for:
// a repeating id generator passing a new record under it would let the
// retained record's next settle delete that new row as though the daemon had
// consumed it, so the enqueue must reject outright and roll back.
test("enqueueIntent rejects a clientMutationId a retained consumed record still holds and rolls back its sequence allocation", async () => {
	await storage.retainConsumed(["mutation-held"]);
	const repeatingIdStorage = new MutationOutboxSQLite(port, {
		createMutationId: () => "mutation-held",
		now: () => 1234,
	});

	await expect(repeatingIdStorage.enqueueIntent(intent("repeated payload", "local:b"))).rejects.toThrow();

	expect(rawRow("mutation_outbox", "mutation-held")).toBeUndefined();
	expect(database.prepare("SELECT * FROM mutation_sequence WHERE target_ref = ?").get("local:b")).toBeUndefined();
	expect(await storage.listRetainedConsumed()).toEqual(["mutation-held"]);
});

test("enqueueInterruptAndCancel rejects a clientMutationId already active elsewhere and rolls back the whole Stop write", async () => {
	let nextId = "mutation-waiting";
	const store = new MutationOutboxSQLite(port, { createMutationId: () => nextId, now: () => 1234 });
	const waiting = await store.enqueueIntent(intent("still waiting"));
	nextId = "mutation-shared";
	const refused = await store.enqueueIntent(intent("refused elsewhere", "local:elsewhere"));
	await store.transferToRecovery(refused.clientMutationId, "rejected");

	// The Stop's interrupt would collide with the recovery record's id, so the
	// whole transaction - the cancel scan, the stop-epoch bump and the sequence
	// allocation - must roll back rather than half-apply.
	await expect(store.enqueueInterruptAndCancel(interruptIntent(TARGET))).rejects.toThrow();

	expect(rawRow("mutation_outbox", waiting.clientMutationId)).toMatchObject({ state: "submitting" });
	expect(database.prepare("SELECT * FROM mutation_outbox WHERE method = 'turn/interrupt'").all()).toHaveLength(0);
	expect(
		database.prepare("SELECT stop_epoch, last_sequence FROM mutation_sequence WHERE target_ref = ?").get(TARGET),
	).toMatchObject({
		stop_epoch: 0,
		last_sequence: 1,
	});
});

test("enqueueIntent defaults the mutation id through expo-crypto's SecureRandomSource, never a bare Web Crypto global", async () => {
	const originalCrypto = globalThis.crypto;
	// Simulate a host with no Web Crypto global at all - the case React Native
	// does not guarantee - to falsify a default that dereferences it directly.
	// @ts-expect-error - deliberately removing the global for this assertion.
	delete globalThis.crypto;
	try {
		const defaultIdStorage = new MutationOutboxSQLite(port, { now: () => 1234 });
		const persisted = await defaultIdStorage.enqueueIntent(intent("no bare crypto global", "local:no-crypto"));
		expect(persisted.clientMutationId).toMatch(/^expo-crypto-/);
	} finally {
		globalThis.crypto = originalCrypto;
	}
});

// Oracle: "concurrent tabs allocate one gap-free per-target sequence" (mutationOutbox.test.ts:176).
test("intentSequence is gap-free and per target ref", async () => {
	const first = await storage.enqueueIntent(intent("first", "local:a"));
	const second = await storage.enqueueIntent(intent("second", "local:a"));
	const other = await storage.enqueueIntent(intent("other", "local:b"));
	expect([first.intentSequence, second.intentSequence]).toEqual([1, 2]);
	expect(other.intentSequence).toBe(1);
});

// This deterministic reentrant call exercises the statement interleaving that
// could otherwise make two enqueue operations compute the same sequence.
test("enqueueIntent's sequence allocation never collides when enqueue operations interleave", async () => {
	let otherNext = 0;
	const storageB = new MutationOutboxSQLite(port, { createMutationId: () => `other-${++otherNext}`, now: () => 5678 });

	let sequenceAllocations = 0;
	let recordB: ReturnType<typeof storageB.enqueueIntent> | undefined;
	const racingAdapter: SqliteSync = {
		...port,
		getFirstSync: <T>(sql: string, ...params: (string | number)[]) => {
			const result = port.getFirstSync<T>(sql, ...params);
			sequenceAllocations += 1;
			// The old allocator's first getFirstSync is its standalone sequence
			// read. Re-enter with a second storage instance before that allocator
			// can persist its computed value. An atomic INSERT ... RETURNING
			// allocator has already committed the next sequence by this point.
			if (sequenceAllocations === 1) recordB = storageB.enqueueIntent(intent("handle B", TARGET));
			return result;
		},
	};
	const racingStorage = new MutationOutboxSQLite(racingAdapter, {
		createMutationId: () => "handle-a",
		now: () => 1234,
	});

	const recordA = await racingStorage.enqueueIntent(intent("handle A", TARGET));
	if (!recordB) throw new Error("reentrant enqueue did not run");
	const persistedB = await recordB;

	const sequences = database
		.prepare("SELECT intent_sequence FROM mutation_outbox WHERE target_ref = ? ORDER BY intent_sequence")
		.all(TARGET)
		.map((row) => (row as { intent_sequence: number }).intent_sequence);
	expect([recordA.intentSequence, persistedB.intentSequence].sort()).toEqual([1, 2]);
	expect(sequences).toEqual([1, 2]);
	expect(
		database.prepare("SELECT last_sequence FROM mutation_sequence WHERE target_ref = ?").get(TARGET),
	).toMatchObject({
		last_sequence: 2,
	});
});

// #1937: the native outbox opens one connection per process (nativeMutationRuntime's
// memoized handle), so the single-writer wiring is the contract and no busy policy
// is warranted. These tests use real, separate connections over the real engine to
// pin it: serialized handles share one gap-free sequence, and a handle that cannot
// take SQLite's write lock fails with "database is locked" and leaves nothing
// behind rather than duplicating a sequence.
test("two separate SQLite connections to one outbox file continue the target sequence gap-free", async () => {
	const second = openSqliteSyncDouble(join(directory, "outbox.sqlite"));
	try {
		const secondStorage = new MutationOutboxSQLite(second.port, {
			createMutationId: () => "handle-b",
			now: () => 5678,
		});
		const first = await storage.enqueueIntent(intent("handle A"));
		const fromSecond = await secondStorage.enqueueIntent(intent("handle B"));
		expect([first.intentSequence, fromSecond.intentSequence]).toEqual([1, 2]);
		expect(
			database.prepare("SELECT last_sequence FROM mutation_sequence WHERE target_ref = ?").get(TARGET),
		).toMatchObject({ last_sequence: 2 });
	} finally {
		second.database.close();
	}
});

test("a second connection's enqueue against a held write transaction surfaces SQLite's lock error and leaves nothing behind", async () => {
	const second = openSqliteSyncDouble(join(directory, "outbox.sqlite"));
	try {
		const secondStorage = new MutationOutboxSQLite(second.port, {
			createMutationId: () => "handle-b",
			now: () => 5678,
		});
		// The first handle holds a real write transaction: the lock a second
		// connection cannot take.
		database.exec("BEGIN IMMEDIATE");
		try {
			await expect(secondStorage.enqueueIntent(intent("handle B", "local:contended"))).rejects.toThrow(
				/database is locked/,
			);
			// The rejected savepoint rolled back: no record row, no sequence row.
			expect(database.prepare("SELECT * FROM mutation_outbox WHERE target_ref = ?").all("local:contended")).toEqual([]);
			expect(
				database.prepare("SELECT * FROM mutation_sequence WHERE target_ref = ?").get("local:contended"),
			).toBeUndefined();
		} finally {
			database.exec("ROLLBACK");
		}
		// The lock gone, the same second handle allocates normally.
		const record = await secondStorage.enqueueIntent(intent("handle B after release", "local:contended"));
		expect(record.intentSequence).toBe(1);
	} finally {
		second.database.close();
	}
});

test("enqueueIntent rolls back when target sequence uniqueness rejects a duplicate", async () => {
	const first = await storage.enqueueIntent(intent("keep the first sequence"));
	database.prepare("UPDATE mutation_sequence SET last_sequence = 0 WHERE target_ref = ?").run(TARGET);

	await expect(storage.enqueueIntent(intent("duplicate the first sequence"))).rejects.toThrow();

	expect(rawRow("mutation_outbox", first.clientMutationId)).toBeDefined();
	expect(database.prepare("SELECT * FROM mutation_outbox WHERE target_ref = ?").all(TARGET)).toHaveLength(1);
	expect(
		database.prepare("SELECT last_sequence FROM mutation_sequence WHERE target_ref = ?").get(TARGET),
	).toMatchObject({
		last_sequence: 0,
	});
});

test("markAttempted flips a submitting record's attempted flag and refuses a non-submitting one", async () => {
	const record = await storage.enqueueIntent(intent("attempt me"));
	await expect(storage.markAttempted(record.clientMutationId)).resolves.toBe(true);
	expect(rawRow("mutation_outbox", record.clientMutationId)).toMatchObject({ attempted: 1 });
	await expect(storage.markAttempted("missing")).resolves.toBe(false);

	const blocked = await storage.enqueueIntent(intent("already blocked", "local:blocked"));
	await storage.markUnknown(blocked.clientMutationId, "blockedUnknown");
	await expect(storage.markAttempted(blocked.clientMutationId)).resolves.toBe(false);
	expect(rawRow("mutation_outbox", blocked.clientMutationId)).toMatchObject({ attempted: 0 });
});

test("markUnknown sets the given state and its onlyAttempted guard refuses an un-attempted record", async () => {
	const record = await storage.enqueueIntent(intent("unknown outcome"));
	await expect(storage.markUnknown(record.clientMutationId, "blockedUnknown", { onlyAttempted: true })).resolves.toBe(
		false,
	);
	expect(rawRow("mutation_outbox", record.clientMutationId)).toMatchObject({ state: "submitting" });

	await storage.markAttempted(record.clientMutationId);
	await expect(storage.markUnknown(record.clientMutationId, "blockedUnknown", { onlyAttempted: true })).resolves.toBe(
		true,
	);
	expect(rawRow("mutation_outbox", record.clientMutationId)).toMatchObject({ state: "blockedUnknown" });
});

// Oracle: "markUnknown's state parameter names exactly blockedUnknown"
// (mutationOutboxIndexedDB.cancel.test.ts:519, the web's 79ecf2839
// narrowing) - the native adapter never received. The compile-time guard
// against writing "canceled" or "submitting" through the uncertain-outcome
// path: "canceled" is the user's durable decision (only an explicit user
// Retry releases it), and "submitting" is the settle/reopen paths' verdict,
// never this one's. The two misuse bindings are type-level only and never
// execute.
test("markUnknown's state parameter names exactly blockedUnknown", async () => {
	const record = await storage.enqueueIntent(intent("typed row"));
	await expect(storage.markUnknown(record.clientMutationId, "blockedUnknown")).resolves.toBe(true);

	const legal: Parameters<MutationOutboxSQLite["markUnknown"]>[1] = "blockedUnknown";
	// @ts-expect-error markUnknown cannot name "canceled"
	const misusedCanceled: Parameters<MutationOutboxSQLite["markUnknown"]>[1] = "canceled";
	// @ts-expect-error markUnknown cannot name "submitting"
	const misusedSubmitting: Parameters<MutationOutboxSQLite["markUnknown"]>[1] = "submitting";
	expect([legal, misusedCanceled, misusedSubmitting].filter((value) => value === "blockedUnknown")).toEqual([
		"blockedUnknown",
	]);
	// Nothing but the one legal call ever ran: the row is exactly where the
	// call above left it.
	await expect(storage.getOutbox(record.clientMutationId)).resolves.toMatchObject({ state: "blockedUnknown" });
});

// The runtime half of the same guard: a caller with no types at all (a JS
// bridge, a deserialized argument) must not be able to create a "canceled"
// row through the uncertain-outcome path either. The refusal is loud, the
// same contract-violation style as enqueueIntent's "targetRef is required".
test("markUnknown refuses a runtime state other than blockedUnknown", async () => {
	const record = await storage.enqueueIntent(intent("runtime guarded"));
	const untyped = storage.markUnknown.bind(storage) as unknown as (id: string, state: string) => Promise<boolean>;
	await expect(untyped(record.clientMutationId, "canceled")).rejects.toThrow();
	await expect(untyped(record.clientMutationId, "submitting")).rejects.toThrow();
	expect(rawRow("mutation_outbox", record.clientMutationId)).toMatchObject({ state: "submitting" });
});

// Oracle: "a pending receipt atomically hands input display from transport
// outbox to durable optimistic state" (mutationOutbox.test.ts:235).
test("settleReceipt moves a pending, input-carrying record into the optimistic table", async () => {
	const record = await storage.enqueueIntent({
		...intent("pending incorporation"),
		composerText: "composer-only source text",
		optimisticDisplay: { method: "turn/queue", input: [{ type: "text", text: "pending incorporation" }] },
	});
	await expect(storage.settleReceipt(record.clientMutationId, "pending")).resolves.toBe(true);
	expect(rawRow("mutation_outbox", record.clientMutationId)).toBeUndefined();
	expect(rawRow("mutation_optimistic", record.clientMutationId)).toMatchObject({
		state: "accepted",
		composer_text: null,
	});
});

// RoboRev PR #1873 Medium: the accepted optimistic copy is built
// field-by-field (never a spread, so recovery evidence cannot leak into it),
// and it dropped the enqueue-time instance. The copy carries it now, the way
// every other record shape does - the identity survives the outbox ->
// optimistic transition a pending receipt makes.
test("settleReceipt's accepted optimistic copy keeps the enqueue-time instance", async () => {
	const record = await storage.enqueueIntent({
		...intent("accepted with identity"),
		instanceId: "instance-at-click",
		optimisticDisplay: { input: [{ type: "text", text: "accepted with identity" }] },
	});
	await expect(storage.settleReceipt(record.clientMutationId, "pending")).resolves.toBe(true);
	expect(rawRow("mutation_optimistic", record.clientMutationId)).toMatchObject({ instance_id: "instance-at-click" });

	openStorage();
	await expect(storage.getOptimistic(record.clientMutationId)).resolves.toMatchObject({
		state: "accepted",
		instanceId: "instance-at-click",
	});
});

// A receipt names the queue entry its accepted copy came from; that lineage is
// what retires the pending row once the consuming mutation settles, so the
// column must survive the write and the read-back.
test("settleReceipt persists a receipt-supplied queueEntryIds on the accepted copy", async () => {
	const record = await storage.enqueueIntent({
		...intent("accepted with lineage"),
		optimisticDisplay: { input: [{ type: "text", text: "accepted with lineage" }] },
	});
	await expect(
		storage.settleReceipt(record.clientMutationId, "pending", ["queue-entry-1", "queue-entry-2"]),
	).resolves.toBe(true);

	await expect(storage.getOptimistic(record.clientMutationId)).resolves.toMatchObject({
		state: "accepted",
		queueEntryIds: ["queue-entry-1", "queue-entry-2"],
	});
	expect((await storage.listOptimistic())[0]).toMatchObject({
		queueEntryIds: ["queue-entry-1", "queue-entry-2"],
	});
	openStorage();
	await expect(storage.getOptimistic(record.clientMutationId)).resolves.toMatchObject({
		queueEntryIds: ["queue-entry-1", "queue-entry-2"],
	});
});

test("settleReceipt clears attempt evidence from the accepted optimistic record", async () => {
	const record = await storage.enqueueIntent({
		...intent("attempted before receipt"),
		optimisticDisplay: { input: [{ type: "text", text: "attempted before receipt" }] },
	});
	await storage.markAttempted(record.clientMutationId);

	await expect(storage.settleReceipt(record.clientMutationId, "pending")).resolves.toBe(true);

	expect(rawRow("mutation_optimistic", record.clientMutationId)).toMatchObject({ attempted: 0 });
	const accepted = await storage.getOptimistic(record.clientMutationId);
	expect(accepted).toMatchObject({ state: "accepted" });
	expect(accepted).not.toHaveProperty("attempted");
});

// Oracle: "a pending receipt settles a receipt-only control without creating
// optimistic display" (mutationOutbox.test.ts:280).
test("settleReceipt drops a receipt-only control with no optimistic input to carry", async () => {
	const record = await storage.enqueueIntent({
		targetRef: TARGET,
		threadId: "thread-1",
		method: "turn/interrupt",
		payload: { ref: TARGET },
		attachments: [],
		optimisticDisplay: { method: "turn/interrupt" },
	});
	await expect(storage.settleReceipt(record.clientMutationId, "pending")).resolves.toBe(true);
	expect(rawRow("mutation_outbox", record.clientMutationId)).toBeUndefined();
	expect(rawRow("mutation_optimistic", record.clientMutationId)).toBeUndefined();
});

test("settleReceipt reports false for a record that is in none of the three tables", async () => {
	await expect(storage.settleReceipt("missing", "pending")).resolves.toBe(false);
});

// The supersede sweep runs BEFORE the settlement's own deletes, so the test
// faults the settlement delete (the outbox row), not the sweep itself: the
// sweep's successful removal of the earlier note must roll back with the
// failed settlement. Faulting the sweep instead would prove nothing about the
// shared transaction, since SQLite already aborts that one statement's delete
// on its own. The trigger is dropped in the finally so no schema state leaks
// past the contract. The web adapter's beforeCommit seam proves general
// settlement atomicity (mutationOutbox.test.ts), but it seeds no note recovery
// row, so this sweep-within-settlement rollback is verified here only.
async function expectFailedSettlementRollsBackSweep(settle: (clientMutationId: string) => Promise<unknown>) {
	const older = await storage.enqueueIntent(noteIntent("refused older"));
	await storage.transferToRecovery(older.clientMutationId, "rejected", "note refused");
	const settling = await storage.enqueueIntent(noteIntent("accepted now"));

	database.exec(
		`CREATE TRIGGER reject_settle_delete BEFORE DELETE ON mutation_outbox
		 WHEN OLD.client_mutation_id = '${settling.clientMutationId}'
		 BEGIN SELECT RAISE(ABORT, 'settle failed'); END`,
	);
	try {
		await expect(settle(settling.clientMutationId)).rejects.toThrow("settle failed");
		// The sweep already deleted the earlier note; only a shared savepoint
		// restores it once the settlement delete fails.
		expect(rawRow("mutation_recovery", older.clientMutationId)).toMatchObject({ method: "notes/human/set" });
		expect(rawRow("mutation_outbox", settling.clientMutationId)).toMatchObject({ method: "notes/human/set" });
	} finally {
		database.exec("DROP TRIGGER reject_settle_delete");
	}
}

test("a failed settlement delete rolls settleReceipt's supersede sweep back", async () => {
	await expectFailedSettlementRollsBackSweep((id) => storage.settleReceipt(id, "pending"));
});

test("a failed settlement delete rolls settleApplied's supersede sweep back", async () => {
	await expectFailedSettlementRollsBackSweep((id) => storage.settleApplied(id));
});

// Oracle: settleReceipt resolves "outbox ?? recovery ?? optimistic" as its
// source (mutationOutboxIndexedDB.ts settleReceipt) so a receipt that arrives
// after the record already moved to recovery still retires it there, instead
// of returning false and leaving a stale recovery row behind.
test("settleReceipt consults recovery when the outbox no longer holds the record", async () => {
	const record = await storage.enqueueIntent({
		...intent("recovered then receipted"),
		optimisticDisplay: { input: [{ type: "text", text: "recovered then receipted" }] },
	});
	await storage.transferToRecovery(record.clientMutationId, "rejected", "turn is not active");
	await expect(storage.settleReceipt(record.clientMutationId, "pending")).resolves.toBe(true);
	expect(rawRow("mutation_recovery", record.clientMutationId)).toBeUndefined();
	// The recovery source carried recoveryKind/recoveryReason/attempted - the
	// promoted optimistic row must not inherit them (oracle: settleReceipt
	// builds its accepted record from an explicit field list, never a spread).
	expect(rawRow("mutation_optimistic", record.clientMutationId)).toMatchObject({
		state: "accepted",
		recovery_kind: null,
		recovery_reason: null,
	});
});

// A transition landing on an existing id must replace the complete row, so a
// stale payload/display cannot survive a receipt handoff. Seed a stale row
// directly because the port's own methods keep a record's id content fixed.
test("settleReceipt's optimistic insert fully replaces a stale row rather than only refreshing state", async () => {
	const record = await storage.enqueueIntent({
		...intent("fresh display"),
		optimisticDisplay: { input: [{ type: "text", text: "fresh display" }] },
	});
	database
		.prepare(
			`INSERT INTO mutation_optimistic (client_mutation_id, version, origin_client_id, target_ref, thread_id,
				method, payload, attachments, optimistic_display, composer_text, intent_sequence, created_at, state,
				attempted, recovery_kind, recovery_reason)
			 VALUES (?, 1, NULL, ?, ?, ?, ?, '[]', ?, NULL, 0, 0, 'accepted', 0, NULL, NULL)`,
		)
		.run(
			record.clientMutationId,
			TARGET,
			"thread-1",
			"turn/queue",
			JSON.stringify({
				ref: TARGET,
				input: [{ type: "text", text: "stale" }],
				clientMutationId: record.clientMutationId,
			}),
			JSON.stringify({ input: [{ type: "text", text: "stale" }] }),
		);

	await expect(storage.settleReceipt(record.clientMutationId, "pending")).resolves.toBe(true);
	expect(rawRow("mutation_optimistic", record.clientMutationId)).toMatchObject({
		payload: JSON.stringify({
			ref: TARGET,
			input: [{ type: "text", text: "fresh display" }],
			clientMutationId: record.clientMutationId,
		}),
		optimistic_display: JSON.stringify({ input: [{ type: "text", text: "fresh display" }] }),
	});
});

test("settleReceipt drops an existing optimistic record when a later receipt no longer carries a display to retain", async () => {
	const record = await storage.enqueueIntent({
		...intent("carried once"),
		optimisticDisplay: { input: [{ type: "text", text: "carried once" }] },
	});
	await storage.settleReceipt(record.clientMutationId, "pending");
	expect(rawRow("mutation_optimistic", record.clientMutationId)).toMatchObject({ state: "accepted" });
	await expect(storage.settleReceipt(record.clientMutationId, "applied")).resolves.toBe(true);
	expect(rawRow("mutation_optimistic", record.clientMutationId)).toBeUndefined();
});

// Falsifies the settleReceipt handoff's atomicity. The handoff writes the
// optimistic row BEFORE deleting the outbox row, so a fault has to land on
// the outbox delete (not the optimistic insert) to prove the insert itself
// gets rolled back rather than surviving as an orphaned duplicate - the same
// shape as the oracle's "an aborted pending receipt handoff retains the
// transport owner without an optimistic duplicate"
// (mutationOutbox.test.ts, beforeCommit("settleReceipt")).
test("a failed pending receipt handoff leaves the outbox record with no optimistic duplicate", async () => {
	const record = await storage.enqueueIntent({
		...intent("do not leave a display gap"),
		optimisticDisplay: { method: "turn/queue", input: [{ type: "text", text: "do not leave a display gap" }] },
	});
	database.exec(
		"CREATE TRIGGER reject_outbox_delete BEFORE DELETE ON mutation_outbox BEGIN SELECT RAISE(ABORT, 'handoff failed'); END",
	);
	await expect(storage.settleReceipt(record.clientMutationId, "pending")).rejects.toThrow("handoff failed");
	expect(rawRow("mutation_outbox", record.clientMutationId)).toBeDefined();
	expect(rawRow("mutation_optimistic", record.clientMutationId)).toBeUndefined();
});

// Oracle: "applied settlement dominates unknown in either response order..." (mutationOutbox.test.ts:193).
test("settleApplied removes a record from whichever table currently holds it", async () => {
	const outboxRecord = await storage.enqueueIntent(intent("still in outbox"));
	await expect(storage.settleApplied(outboxRecord.clientMutationId)).resolves.toMatchObject({
		clientMutationId: outboxRecord.clientMutationId,
	});
	expect(rawRow("mutation_outbox", outboxRecord.clientMutationId)).toBeUndefined();
	await expect(storage.settleApplied(outboxRecord.clientMutationId)).resolves.toBeUndefined();

	const optimisticRecord = await storage.enqueueIntent({
		...intent("already accepted"),
		optimisticDisplay: { input: [{ type: "text", text: "already accepted" }] },
	});
	await storage.settleReceipt(optimisticRecord.clientMutationId, "pending");
	await expect(storage.settleApplied(optimisticRecord.clientMutationId)).resolves.toMatchObject({
		clientMutationId: optimisticRecord.clientMutationId,
	});
	expect(rawRow("mutation_optimistic", optimisticRecord.clientMutationId)).toBeUndefined();

	const recoveryRecord = await storage.enqueueIntent(intent("in recovery"));
	await storage.transferToRecovery(recoveryRecord.clientMutationId, "rejected");
	await expect(storage.settleApplied(recoveryRecord.clientMutationId)).resolves.toMatchObject({
		clientMutationId: recoveryRecord.clientMutationId,
	});
	expect(rawRow("mutation_recovery", recoveryRecord.clientMutationId)).toBeUndefined();
});

// Oracle: "a rejection carries its reason into recovery" (mutationOutbox.test.ts:221).
test("transferToRecovery moves a record out of the outbox and carries the daemon's reason", async () => {
	const record = await storage.enqueueIntent(intent("steer that lost its turn"));
	const recovery = await storage.transferToRecovery(record.clientMutationId, "rejected", "turn is not active");
	expect(recovery).toMatchObject({
		clientMutationId: record.clientMutationId,
		recoveryKind: "rejected",
		recoveryReason: "turn is not active",
	});
	expect(rawRow("mutation_outbox", record.clientMutationId)).toBeUndefined();
	expect(rawRow("mutation_recovery", record.clientMutationId)).toMatchObject({ recovery_reason: "turn is not active" });
});

test("a legacy attempted row without a count counts as an earlier attempt when its retry is refused", async () => {
	const record = await storage.enqueueIntent(intent("sent before the count existed"));
	await storage.markAttempted(record.clientMutationId);
	database
		.prepare("UPDATE mutation_outbox SET unresolved_attempts = 0 WHERE client_mutation_id = ?")
		.run(record.clientMutationId);
	await storage.markAttempted(record.clientMutationId);
	await storage.transferToRecovery(record.clientMutationId, "rejected", "refused", { wireDeliveryUncertain: true });
	expect(await storage.getRecovery(record.clientMutationId)).toMatchObject({ state: "blockedUnknown" });
});

test("transferToRecovery reports undefined for a record that is not in the outbox", async () => {
	await expect(storage.transferToRecovery("missing", "orphaned")).resolves.toBeUndefined();
});

// Falsifies transferToRecovery's atomicity. The transfer writes the recovery
// row BEFORE deleting the outbox row, so a fault has to land on the outbox
// delete (not the recovery insert) to prove the insert itself gets rolled
// back rather than surviving as an orphaned duplicate - the same shape as
// the oracle's "an aborted rejection transfer leaves the outbox record
// durable and creates no recovery gap"
// (mutationOutbox.test.ts, beforeCommit("transferToRecovery")).
test("a failed recovery transfer leaves the outbox record durable with no recovery row", async () => {
	const record = await storage.enqueueIntent(intent("do not lose me"));
	database.exec(
		"CREATE TRIGGER reject_outbox_delete BEFORE DELETE ON mutation_outbox BEGIN SELECT RAISE(ABORT, 'transfer failed'); END",
	);
	await expect(storage.transferToRecovery(record.clientMutationId, "rejected")).rejects.toThrow("transfer failed");
	expect(rawRow("mutation_outbox", record.clientMutationId)).toBeDefined();
	expect(rawRow("mutation_recovery", record.clientMutationId)).toBeUndefined();
});

// Recovery rows belong to the draft at the retired ref. A resume moves the
// message rows it is answering, but the old session's editing captures stay
// where its draft can still settle them.
test("retarget leaves recovery rows with the retired ref and moves only waiting outbox rows", async () => {
	const destination = "local:thread-2";
	const kinds = ["editing", "rejected", "orphaned"] as const;
	const ids: string[] = [];
	for (const kind of kinds) {
		const record = await storage.enqueueIntent(noteIntent(`recovery ${kind}`));
		await storage.transferToRecovery(record.clientMutationId, kind, `reason ${kind}`);
		database
			.prepare(
				`UPDATE mutation_recovery
				 SET composer_text = ?, composer_mentions = ?, draft_capture_token = ?, origin_client_id = ?
				 WHERE client_mutation_id = ?`,
			)
			.run(
				`text ${kind}`,
				JSON.stringify([{ kind: "skill", name: "skill", offset: 0 }]),
				`capture-${kind}`,
				`origin-${kind}`,
				record.clientMutationId,
			);
		ids.push(record.clientMutationId);
	}
	const other = await storage.enqueueIntent(noteIntent("other ref", "local:other"));
	await storage.transferToRecovery(other.clientMutationId, "rejected");
	const movingOutbox = await storage.enqueueIntent(noteIntent("still queued"));

	expect(
		storage.retarget(TARGET, {
			ref: destination,
			wireRef: "wire-2",
			threadId: "thread-2",
			instanceId: "instance-2",
		}),
	).toEqual([movingOutbox.clientMutationId]);

	for (const [index, id] of ids.entries()) {
		const kind = kinds[index];
		const row = rawRow("mutation_recovery", id)!;
		expect(row).toMatchObject({
			target_ref: TARGET,
			thread_id: "thread-1",
			composer_text: `text ${kind}`,
			draft_capture_token: `capture-${kind}`,
			origin_client_id: `origin-${kind}`,
			recovery_kind: kind,
			recovery_reason: `reason ${kind}`,
			state: "submitting",
		});
		expect(JSON.parse(row.composer_mentions!)).toEqual([{ kind: "skill", name: "skill", offset: 0 }]);
		expect(JSON.parse(row.payload)).toEqual({
			ref: TARGET,
			expectedInstanceId: "instance-1",
			note: `recovery ${kind}`,
			clientMutationId: id,
		});
	}

	const otherRow = rawRow("mutation_recovery", other.clientMutationId)!;
	expect(otherRow).toMatchObject({ target_ref: "local:other", thread_id: "thread-1" });
	expect(JSON.parse(otherRow.payload)).toMatchObject({ ref: "local:other", expectedInstanceId: "instance-1" });
});

// --- Read path --------------------------------------------------------------

test("listTargetRefs reports every ref with a waiting outbox or optimistic record", async () => {
	await storage.enqueueIntent(intent("a", "local:a"));
	const b = await storage.enqueueIntent({
		...intent("b", "local:b"),
		optimisticDisplay: { input: [{ type: "text", text: "b" }] },
	});
	await storage.settleReceipt(b.clientMutationId, "pending");
	await expect(storage.listTargetRefs()).resolves.toEqual(["local:a", "local:b"]);
});

// A Stop leaves the queued row canceled and retained for Retry, so a later
// pass must still be able to name it. The waiting-work answer excludes it
// because only an explicit Retry can move it again.
test("scanTargetRefs keeps a Stop-canceled ref discoverable while reporting no waiting work", async () => {
	await storage.enqueueIntent(intent("queued before the stop"));
	const interrupt = await storage.enqueueInterruptAndCancel(interruptIntent());
	await storage.settleReceipt(interrupt.clientMutationId, "pending");
	expect((await storage.listOutbox(TARGET)).map((record) => record.state)).toEqual(["canceled"]);
	await expect(storage.listTargetRefs()).resolves.toEqual([TARGET]);
	await expect(storage.scanTargetRefs()).resolves.toEqual({ targetRefs: [TARGET], hasWaitingWork: false });
});

// The interval's recurring cost is the storage scan behind it, so counting
// listTargetRefs measures exactly what the timer spends while rows are shown
// but nothing can move on its own.
function recordingOutbox(target: MutationOutboxSQLite) {
	const intervals: Array<() => void> = [];
	const discoveries: Array<{ targets: string[]; reason: string }> = [];
	const outbox = new MutationOutbox(target, {
		getClient: () => new FakeClient("ready"),
		onDiscover: (targets, reason) => {
			discoveries.push({ targets, reason });
		},
		setInterval(callback) {
			intervals.push(callback);
			return intervals.length;
		},
		clearInterval() {},
	});
	return { outbox, intervals, discoveries };
}

const flushDiscovery = () => new Promise<void>((resolve) => setTimeout(resolve, 0));

test("an outbox with waiting work keeps the two-second scan cadence", async () => {
	await storage.enqueueIntent(intent("waiting work"));
	const listTargetRefs = vi.spyOn(storage, "listTargetRefs");
	const { outbox, intervals, discoveries } = recordingOutbox(storage);
	await outbox.start();
	await vi.waitFor(() => expect(discoveries.length).toBeGreaterThanOrEqual(1));
	for (let tick = 0; tick < 30; tick += 1) {
		intervals[0]?.();
		await flushDiscovery();
	}
	await outbox.stop();
	expect(listTargetRefs).toHaveBeenCalledTimes(31);
});

// A Stop-canceled row can only move on an explicit Retry, so counting it as
// waiting work used to hold native at the two-second cadence for as long as
// the canceled row was offered.
test("a Stop-canceled row kept for Retry does not hold the two-second cadence", async () => {
	const listTargetRefs = vi.spyOn(storage, "listTargetRefs");
	const { outbox, intervals, discoveries } = recordingOutbox(storage);
	await outbox.start();
	await vi.waitFor(() => expect(discoveries.length).toBeGreaterThanOrEqual(1));
	await outbox.enqueueIntent(intent("queued before the stop"));
	const interrupt = await outbox.enqueueInterruptAndCancel(interruptIntent());
	await storage.settleReceipt(interrupt.clientMutationId, "pending");
	await flushDiscovery();
	expect((await storage.listOutbox(TARGET)).map((record) => record.state)).toEqual(["canceled"]);
	await expect(storage.listTargetRefs()).resolves.toEqual([TARGET]);
	const scansAfterStop = listTargetRefs.mock.calls.length;
	for (let tick = 0; tick < 30; tick += 1) {
		intervals[0]?.();
		await flushDiscovery();
	}
	await outbox.stop();
	// 2s, 4s, 8s, 16s: four scans in an idle minute, not thirty.
	const scans = listTargetRefs.mock.calls.length - scansAfterStop;
	expect(scans).toBeGreaterThanOrEqual(1);
	expect(scans).toBeLessThanOrEqual(5);
});

test("getOptimistic and getRecovery read back what settleReceipt and transferToRecovery wrote", async () => {
	const accepted = await storage.enqueueIntent({
		...intent("accepted"),
		optimisticDisplay: { input: [{ type: "text", text: "accepted" }] },
	});
	await storage.settleReceipt(accepted.clientMutationId, "pending");
	await expect(storage.getOptimistic(accepted.clientMutationId)).resolves.toMatchObject({ state: "accepted" });
	await expect(storage.getOptimistic("missing")).resolves.toBeUndefined();
	// An accepted copy awaiting the authoritative read is still work, even
	// though the outbox no longer holds a row for the ref.
	await expect(storage.scanTargetRefs()).resolves.toEqual({ targetRefs: [TARGET], hasWaitingWork: true });

	const recovered = await storage.enqueueIntent(intent("recovered"));
	await storage.transferToRecovery(recovered.clientMutationId, "rejected", "turn is not active");
	await expect(storage.getRecovery(recovered.clientMutationId)).resolves.toMatchObject({
		recoveryReason: "turn is not active",
	});
});

test("listRecovery scopes composite targets and discardRecovery requires the exact target", async () => {
	const targetA = JSON.stringify(["hub-a", "same-ref"]);
	const targetB = JSON.stringify(["hub-b", "same-ref"]);
	const first = await storage.enqueueIntent({
		...intent("first", targetA),
		composerText: "first source",
		attachments: [{ presentationId: "image-a", marker: 3, name: "a.png", mediaType: "image/png" }],
	});
	const second = await storage.enqueueIntent(intent("second", targetA));
	const other = await storage.enqueueIntent(intent("other hub", targetB));
	await storage.transferToRecovery(first.clientMutationId, "rejected", "refused");
	await storage.transferToRecovery(second.clientMutationId, "orphaned");
	await storage.transferToRecovery(other.clientMutationId, "rejected");

	const scoped = await storage.listRecovery(targetA);
	expect(scoped.map((record) => record.clientMutationId)).toEqual([first.clientMutationId, second.clientMutationId]);
	expect(scoped[0]).toMatchObject({
		composerText: "first source",
		targetRef: targetA,
		attachments: [{ presentationId: "image-a", marker: 3 }],
	});
	await expect(storage.listRecovery(targetB)).resolves.toEqual([
		expect.objectContaining({ clientMutationId: other.clientMutationId }),
	]);

	await expect(storage.discardRecovery(first.clientMutationId, targetB)).resolves.toBe(false);
	await expect(storage.getRecovery(first.clientMutationId)).resolves.toBeDefined();
	await expect(storage.discardRecovery(first.clientMutationId, targetA)).resolves.toBe(true);
	await expect(storage.getRecovery(first.clientMutationId)).resolves.toBeUndefined();
});

test("orphanTarget leaves the person's Stop-held row and another method's accepted record", async () => {
	const held = await storage.enqueueIntent(intent("held"));
	await storage.enqueueInterruptAndCancel(interruptIntent(TARGET));
	const note = await storage.enqueueIntent({ ...intent("note"), method: "notes/human/set" });
	await storage.settleReceipt(note.clientMutationId, "pending");

	const orphaned = await storage.orphanTarget(TARGET);

	expect(orphaned).not.toContain(held.clientMutationId);
	expect((await storage.listOutbox(TARGET)).map((row) => row.clientMutationId)).toEqual([held.clientMutationId]);
	expect((await storage.listOptimistic(TARGET)).map((row) => row.clientMutationId)).toEqual([note.clientMutationId]);
});

test("discardUndelivered removes only that target's blocked or Stop-canceled row", async () => {
	const blocked = await storage.enqueueIntent(intent("blocked"));
	const waiting = await storage.enqueueIntent(intent("waiting"));
	await storage.markAttempted(blocked.clientMutationId);
	await storage.markUnknown(blocked.clientMutationId, "blockedUnknown");
	const held = await storage.enqueueIntent(intent("held", "local:thread-2"));
	await storage.enqueueInterruptAndCancel(interruptIntent("local:thread-2"));

	await expect(storage.discardUndelivered(blocked.clientMutationId, "local:thread-2")).resolves.toBe(false);
	await expect(storage.discardUndelivered(waiting.clientMutationId, TARGET)).resolves.toBe(false);
	await expect(storage.discardUndelivered(blocked.clientMutationId, TARGET)).resolves.toBe(true);
	await expect(storage.discardUndelivered(held.clientMutationId, "local:thread-2")).resolves.toBe(true);

	expect(rawRow("mutation_outbox", blocked.clientMutationId)).toBeUndefined();
	expect(rawRow("mutation_outbox", held.clientMutationId)).toBeUndefined();
	expect(rawRow("mutation_outbox", waiting.clientMutationId)).toMatchObject({ state: "submitting" });
	await expect(storage.nextDispatchable(TARGET)).resolves.toMatchObject({ clientMutationId: waiting.clientMutationId });
});

test("releaseCanceled sends a held row after the Stop that held it, and never past a newer Stop", async () => {
	const held = await storage.enqueueIntent(intent("held"));
	const stop = await storage.enqueueInterruptAndCancel(interruptIntent());
	const barrier = { stopEpoch: await storage.readStopEpoch(TARGET) };

	await expect(storage.releaseCanceled(held.clientMutationId, "local:thread-2", barrier)).resolves.toBe(false);
	await expect(storage.releaseCanceled(stop.clientMutationId, TARGET, barrier)).resolves.toBe(false);
	await expect(storage.releaseCanceled(held.clientMutationId, TARGET, barrier)).resolves.toBe(true);

	const released = await storage.getOutbox(held.clientMutationId);
	expect(released).toMatchObject({ state: "submitting", attempted: false });
	expect(released?.intentSequence).toBeGreaterThan(stop.intentSequence);
	await expect(storage.nextDispatchable(TARGET)).resolves.toMatchObject({ clientMutationId: stop.clientMutationId });

	const again = await storage.enqueueIntent(intent("held again"));
	await storage.enqueueInterruptAndCancel(interruptIntent());
	await expect(storage.releaseCanceled(again.clientMutationId, TARGET, barrier)).resolves.toBe(false);
	expect((await storage.getOutbox(again.clientMutationId))?.state).toBe("canceled");
});

test("listOptimistic scopes to a target ref and sorts by intentSequence", async () => {
	const a = await storage.enqueueIntent({
		...intent("a"),
		optimisticDisplay: { input: [{ type: "text", text: "a" }] },
	});
	const b = await storage.enqueueIntent({
		...intent("b"),
		optimisticDisplay: { input: [{ type: "text", text: "b" }] },
	});
	const other = await storage.enqueueIntent({
		...intent("other target", "local:thread-2"),
		optimisticDisplay: { input: [{ type: "text", text: "other target" }] },
	});
	await storage.settleReceipt(a.clientMutationId, "pending");
	await storage.settleReceipt(b.clientMutationId, "pending");
	await storage.settleReceipt(other.clientMutationId, "pending");

	const scoped = await storage.listOptimistic(TARGET);
	expect(scoped.map((record) => record.clientMutationId)).toEqual([a.clientMutationId, b.clientMutationId]);
	await expect(storage.listOptimistic()).resolves.toHaveLength(3);
});

// Oracle: "a blocked lower sequence prevents later dispatch without blocking
// another target" (mutationOutbox.test.ts:540).
test("nextDispatchable returns the lowest-sequence submitting record, blocked by an earlier blockedUnknown on the same target only", async () => {
	const first = await storage.enqueueIntent(intent("first"));
	const second = await storage.enqueueIntent(intent("second"));
	const other = await storage.enqueueIntent(intent("other", "local:thread-2"));
	await storage.markAttempted(first.clientMutationId);
	await storage.markUnknown(first.clientMutationId, "blockedUnknown");

	await expect(storage.nextDispatchable(TARGET)).resolves.toBeUndefined();
	await expect(storage.nextDispatchable("local:thread-2")).resolves.toMatchObject({
		clientMutationId: other.clientMutationId,
	});

	await storage.settleApplied(first.clientMutationId);
	await expect(storage.nextDispatchable(TARGET)).resolves.toMatchObject({ clientMutationId: second.clientMutationId });
});

// #1945 read-path cleanup: the FIFO head is selected as one ordered row, not by
// decoding the target's whole queue and then discarding all but the head. The
// decode count is the work the queue length used to drive.
test("nextDispatchable decodes only the FIFO head row, not the whole target queue", async () => {
	await storage.enqueueIntent(intent("first"));
	await storage.enqueueIntent(intent("second"));
	await storage.enqueueIntent(intent("third"));

	const parse = vi.spyOn(JSON, "parse");
	let parses = 0;
	try {
		await expect(storage.nextDispatchable(TARGET)).resolves.toMatchObject({ state: "submitting" });
	} finally {
		parses = parse.mock.calls.length;
		parse.mockRestore();
	}
	// One row decoded (payload, attachments, optimistic_display, and the
	// nullable queue_entry_ids). Listing the queue first would have decoded all
	// three rows.
	expect(parses).toBe(4);
});

test("restoreProvenAbsent scopes reopening to the target and preserves authoritative records", async () => {
	const omitted = await storage.enqueueIntent(intent("omitted"));
	const named = await storage.enqueueIntent(intent("named"));
	const unrelated = await storage.enqueueIntent(intent("unrelated", "local:thread-2"));
	await storage.markUnknown(omitted.clientMutationId, "blockedUnknown");
	await storage.markUnknown(named.clientMutationId, "blockedUnknown");
	await storage.markUnknown(unrelated.clientMutationId, "blockedUnknown");

	await expect(storage.restoreProvenAbsent(TARGET, new Set([named.clientMutationId]))).resolves.toEqual([
		expect.objectContaining({ clientMutationId: omitted.clientMutationId, state: "submitting" }),
	]);
	await expect(storage.getOutbox(omitted.clientMutationId)).resolves.toMatchObject({ state: "submitting" });
	await expect(storage.getOutbox(named.clientMutationId)).resolves.toMatchObject({ state: "blockedUnknown" });
	await expect(storage.getOutbox(unrelated.clientMutationId)).resolves.toMatchObject({ state: "blockedUnknown" });
});

// Falsifies restoreProvenAbsent's atomicity: a trigger fails the UPDATE for
// the second of two blockedUnknown records on the same target, so the loop
// throws partway through. The savepoint must roll back the first record's
// reopen too, matching every other compound write in this file, instead of
// leaving a partial restore.
test("a failed restore leaves every blockedUnknown record on the target unreopened", async () => {
	const first = await storage.enqueueIntent(intent("first blocked"));
	const second = await storage.enqueueIntent(intent("second blocked"));
	await storage.markUnknown(first.clientMutationId, "blockedUnknown");
	await storage.markUnknown(second.clientMutationId, "blockedUnknown");

	database.exec(
		`CREATE TRIGGER reject_second_restore BEFORE UPDATE ON mutation_outbox
		 WHEN NEW.client_mutation_id = '${second.clientMutationId}'
		 BEGIN SELECT RAISE(ABORT, 'restore failed'); END`,
	);

	await expect(storage.restoreProvenAbsent(TARGET, new Set())).rejects.toThrow("restore failed");
	expect(rawRow("mutation_outbox", first.clientMutationId)).toMatchObject({ state: "blockedUnknown" });
	expect(rawRow("mutation_outbox", second.clientMutationId)).toMatchObject({ state: "blockedUnknown" });
});

// #1945 read-path cleanup: one bulk UPDATE ... RETURNING reopens the omitted set
// and reports the rows it reopened, instead of reading every row on the target
// and updating the blocked ones one at a time. Only the reopened set decodes -
// the rows the shared port contract returns - never the target's others.
test("restoreProvenAbsent decodes only the rows it returns, never the target's others", async () => {
	const first = await storage.enqueueIntent(intent("first blocked"));
	const second = await storage.enqueueIntent(intent("second blocked"));
	await storage.markUnknown(first.clientMutationId, "blockedUnknown");
	await storage.markUnknown(second.clientMutationId, "blockedUnknown");

	const parse = vi.spyOn(JSON, "parse");
	let parses = 0;
	try {
		// Ascending intent_sequence order, the order the prior listing produced;
		// RETURNING alone guarantees no order.
		await expect(storage.restoreProvenAbsent(TARGET, new Set())).resolves.toEqual([
			expect.objectContaining({ clientMutationId: first.clientMutationId, state: "submitting" }),
			expect.objectContaining({ clientMutationId: second.clientMutationId, state: "submitting" }),
		]);
	} finally {
		parses = parse.mock.calls.length;
		parse.mockRestore();
	}
	// Exactly the two returned rows decode (each row's optimistic display,
	// payload, attachments, and nullable queue_entry_ids); the target's other
	// rows are never read.
	expect(parses).toBe(8);
	await expect(storage.getOutbox(first.clientMutationId)).resolves.toMatchObject({ state: "submitting" });
	await expect(storage.getOutbox(second.clientMutationId)).resolves.toMatchObject({ state: "submitting" });
});

// --- Stop's combined durable write (the port's enqueueInterruptAndCancel) ----
//
// Oracle: cmd/evener-hub/frontend/src/stores/mutationOutboxIndexedDB.cancel.test.ts
// - the same storage-level contracts against the real SQLite engine: the
// Stop's click is the cancel moment, the cancellations and the interrupt
// record land together or not at all, and a canceled row is terminal.

// Oracle: "enqueueInterruptAndCancel cancels every non-attempted row for the
// ref and commits the interrupt with them"
// (mutationOutboxIndexedDB.cancel.test.ts:96).
test("enqueueInterruptAndCancel cancels every non-attempted row for the ref and commits the interrupt with them", async () => {
	const queued = await storage.enqueueIntent(intent("queued"));
	const blocked = await storage.enqueueIntent(intent("blocked"));
	await storage.markUnknown(blocked.clientMutationId, "blockedUnknown");
	const inFlight = await storage.enqueueIntent(intent("in flight"));
	await storage.markAttempted(inFlight.clientMutationId);
	const attemptedBlocked = await storage.enqueueIntent(intent("attempted blocked"));
	await storage.markAttempted(attemptedBlocked.clientMutationId);
	await storage.markUnknown(attemptedBlocked.clientMutationId, "blockedUnknown");
	const otherRef = await storage.enqueueIntent(intent("other ref", "local:thread-2"));

	const interrupt = await storage.enqueueInterruptAndCancel(interruptIntent());

	expect(interrupt).toMatchObject({
		method: "turn/interrupt",
		state: "submitting",
		attempted: false,
		// The ref's sequence continues: the interrupt is the ref's fifth intent.
		intentSequence: 5,
	});
	expect((await storage.getOutbox(queued.clientMutationId))?.state).toBe("canceled");
	expect((await storage.getOutbox(blocked.clientMutationId))?.state).toBe("canceled");
	// Attempted rows may be on the wire; cancellation cannot unsend them.
	expect(await storage.getOutbox(inFlight.clientMutationId)).toMatchObject({ state: "submitting", attempted: true });
	expect(await storage.getOutbox(attemptedBlocked.clientMutationId)).toMatchObject({
		state: "blockedUnknown",
		attempted: true,
	});
	expect((await storage.getOutbox(otherRef.clientMutationId))?.state).toBe("submitting");
});

// Oracle: "an aborted enqueueInterruptAndCancel commit leaves no interrupt
// record and no cancellations" (mutationOutboxIndexedDB.cancel.test.ts:129).
// The SQLite fault lands where the write order puts it: the cancellations
// run first, so failing the interrupt INSERT proves they roll back too.
test("a failed enqueueInterruptAndCancel leaves no interrupt record and no cancellations", async () => {
	const queued = await storage.enqueueIntent(intent("queued"));
	database.exec(
		"CREATE TRIGGER reject_interrupt_insert BEFORE INSERT ON mutation_outbox WHEN NEW.method = 'turn/interrupt' \
BEGIN SELECT RAISE(ABORT, 'stop failed'); END",
	);

	await expect(storage.enqueueInterruptAndCancel(interruptIntent())).rejects.toThrow("stop failed");

	expect(rawRow("mutation_outbox", queued.clientMutationId)).toMatchObject({ state: "submitting" });
	const remaining = database.prepare("SELECT method FROM mutation_outbox WHERE target_ref = ?").all(TARGET) as {
		method: string;
	}[];
	expect(remaining.map((row) => row.method)).toEqual(["turn/queue"]);
	// The sequence the failed write allocated - and the stop-epoch bump it
	// made - roll back with everything else: a leftover bump would fence
	// every later enqueue against a Stop that never landed.
	expect(
		database.prepare("SELECT last_sequence, stop_epoch FROM mutation_sequence WHERE target_ref = ?").get(TARGET),
	).toMatchObject({ last_sequence: 1, stop_epoch: 0 });
});

test("enqueueInterruptAndCancel rejects an empty or whitespace targetRef before writing anything", async () => {
	await expect(storage.enqueueInterruptAndCancel(interruptIntent("   "))).rejects.toThrow("targetRef is required");
	expect(database.prepare("SELECT * FROM mutation_outbox").all()).toEqual([]);
	expect(database.prepare("SELECT * FROM mutation_sequence").all()).toEqual([]);
});

// Oracle: "a canceled row never reopens, even across a reload"
// (mutationOutboxIndexedDB.cancel.test.ts:146). The native Stop always carries
// its interrupt, so the reopen proof is restoreProvenAbsent leaving the
// canceled rows - and the interrupt's own submitting row - alone.
test("a canceled row never reopens, even across a fresh storage instance", async () => {
	const queued = await storage.enqueueIntent(intent("queued"));
	const blocked = await storage.enqueueIntent(intent("blocked"));
	await storage.markUnknown(blocked.clientMutationId, "blockedUnknown");
	await storage.enqueueInterruptAndCancel(interruptIntent());

	// Reconciliation proves nothing about these rows; restoreProvenAbsent is
	// the one reopen path, and it must leave them canceled.
	await expect(storage.restoreProvenAbsent(TARGET, new Set())).resolves.toEqual([]);

	// A fresh adapter over the same database - what an app restart is - agrees.
	openStorage();
	await expect(storage.restoreProvenAbsent(TARGET, new Set())).resolves.toEqual([]);
	expect((await storage.getOutbox(queued.clientMutationId))?.state).toBe("canceled");
	expect((await storage.getOutbox(blocked.clientMutationId))?.state).toBe("canceled");
});

// Oracle: "a canceled head row does not park the queue, but a blockedUnknown
// head still does" (mutationOutboxIndexedDB.cancel.test.ts:545).
test("nextDispatchable skips canceled rows without parking the queue, and the interrupt still dispatches", async () => {
	await storage.enqueueIntent(intent("canceled head"));
	const interrupt = await storage.enqueueInterruptAndCancel(interruptIntent());
	// A Stop whose own interrupt never went out would stop nothing: the
	// canceled rows ahead of it do not park the interrupt behind them.
	await expect(storage.nextDispatchable(TARGET)).resolves.toMatchObject({
		clientMutationId: interrupt.clientMutationId,
	});

	await storage.settleApplied(interrupt.clientMutationId);
	const later = await storage.enqueueIntent(intent("later send"));
	// The canceled row was provably never sent, so the later intent may go.
	await expect(storage.nextDispatchable(TARGET)).resolves.toMatchObject({ clientMutationId: later.clientMutationId });

	await storage.settleApplied(later.clientMutationId);
	// Delivery-uncertain rows keep the FIFO closed: skipping them could
	// reorder a send the daemon may already have applied.
	const blockedHead = await storage.enqueueIntent(intent("blocked head"));
	await storage.markUnknown(blockedHead.clientMutationId, "blockedUnknown");
	await storage.enqueueIntent(intent("queued behind"));
	await expect(storage.nextDispatchable(TARGET)).resolves.toBeUndefined();
});

// Oracle: "a canceled row cannot be marked attempted or reclassified back to
// blockedUnknown" (mutationOutboxIndexedDB.cancel.test.ts:506).
test("a canceled row cannot be marked attempted or reclassified back to blockedUnknown", async () => {
	const queued = await storage.enqueueIntent(intent("queued"));
	await storage.enqueueInterruptAndCancel(interruptIntent());

	// Cancellation is terminal: only an explicit Retry releases the row, and a
	// late uncertain-outcome write must not make it reopenable again.
	await expect(storage.markAttempted(queued.clientMutationId)).resolves.toBe(false);
	await expect(storage.markUnknown(queued.clientMutationId, "blockedUnknown")).resolves.toBe(false);
	expect(await storage.getOutbox(queued.clientMutationId)).toMatchObject({ state: "canceled", attempted: false });
});

// Oracle: "an in-flight enqueue whose barrier predates another tab's stop
// commits canceled, not submitting" (mutationOutboxIndexedDB.cancel.test.ts:186).
// The submitter reads the ref's stop epoch at its click, the Stop commits
// while the submission is still in flight, and the write that lands after
// that cancel must commit born-"canceled".
test("an in-flight enqueue whose barrier predates the stop commits canceled, not submitting", async () => {
	const capture = await storage.readStopEpoch(TARGET);
	expect(capture).toBe(0);

	const interrupt = await storage.enqueueInterruptAndCancel(interruptIntent());

	const raced = await storage.enqueueIntent(intent("raced the stop"), { stopEpoch: capture });
	expect(raced).toMatchObject({ state: "canceled", attempted: false });
	// The FIFO head is the stop's own interrupt, never the canceled row behind it.
	await expect(storage.nextDispatchable(TARGET)).resolves.toMatchObject({
		clientMutationId: interrupt.clientMutationId,
	});
});

// Oracle: "an enqueue after the stop captures the bumped epoch and still
// sends" (mutationOutboxIndexedDB.cancel.test.ts:207).
test("an enqueue after the stop captures the bumped epoch and still sends", async () => {
	await storage.enqueueInterruptAndCancel(interruptIntent());
	const capture = await storage.readStopEpoch(TARGET);
	expect(capture).toBe(1);

	// The user clicked send after the stop: the barrier the click captured is
	// the post-stop epoch, nothing intervenes, and the row goes live. A caller
	// passing no barrier at all (a host that never captured) is unchanged.
	const after = await storage.enqueueIntent(intent("sent after the stop"), { stopEpoch: capture });
	const barrierless = await storage.enqueueIntent(intent("no barrier"));
	expect(after.state).toBe("submitting");
	expect(barrierless.state).toBe("submitting");
});

// Oracle: "the stop epoch survives later enqueues, a reload, and both stop
// paths bump it" (mutationOutboxIndexedDB.cancel.test.ts:227). The port
// declares one stop path natively (the combined write); the epoch must ride
// the sequence row every allocation rewrites, not just the ones that bump it.
test("the stop epoch survives later enqueues and a fresh storage instance", async () => {
	// Two instances share one id space, the way every storage in this file
	// shares one database: distinct instances mint distinct ids.
	let next = 0;
	const instance = () =>
		new MutationOutboxSQLite(port, {
			createMutationId: () => `mutation-${++next}`,
			now: () => 1234,
		});

	const first = instance();
	await first.enqueueInterruptAndCancel(interruptIntent());
	await first.enqueueIntent(intent("after the stop"));
	await first.enqueueIntent(intent("and another"));
	await expect(first.readStopEpoch(TARGET)).resolves.toBe(1);

	const reloaded = instance();
	await expect(reloaded.readStopEpoch(TARGET)).resolves.toBe(1);
	await reloaded.enqueueInterruptAndCancel(interruptIntent());
	await expect(reloaded.readStopEpoch(TARGET)).resolves.toBe(2);
});

// SQLite-specific, no IndexedDB analog: a database the pre-barrier adapter
// created has no stop_epoch column on mutation_sequence. The constructor
// migrates it in place - the additive default-0 column is the whole
// migration - and the existing sequence counter survives it.
test("a pre-barrier mutation_sequence table migrates in place without losing its sequence", async () => {
	database.exec("DROP TABLE mutation_sequence");
	database.exec("CREATE TABLE mutation_sequence (target_ref TEXT PRIMARY KEY, last_sequence INTEGER NOT NULL)");
	database.prepare("INSERT INTO mutation_sequence (target_ref, last_sequence) VALUES (?, 7)").run(TARGET);

	openStorage();

	await expect(storage.readStopEpoch(TARGET)).resolves.toBe(0);
	const after = await storage.enqueueIntent(intent("after the migration"));
	expect(after.intentSequence).toBe(8);
	expect(
		database.prepare("SELECT last_sequence, stop_epoch FROM mutation_sequence WHERE target_ref = ?").get(TARGET),
	).toMatchObject({ last_sequence: 8, stop_epoch: 0 });
});

// RoboRev PR #1873 Medium, the same additive-migration style as stop_epoch's:
// the record tables predate the instance_id column (the adapter previously
// dropped the identity entirely), and ALTER TABLE has no IF NOT EXISTS, so
// the constructor checks each table's columns and adds the nullable column -
// the whole migration, no data rewrite. Rows written before the field existed
// read as instanceId-undefined, so their identity falls back to the
// threadId - exactly what a model with no instanceId presents.
test("pre-instanceId record tables migrate in place and their existing rows read as identity-less", async () => {
	database.exec("DROP TABLE mutation_outbox");
	database.exec(`CREATE TABLE mutation_outbox (client_mutation_id TEXT PRIMARY KEY, version INTEGER NOT NULL,
		origin_client_id TEXT, target_ref TEXT NOT NULL, thread_id TEXT, method TEXT NOT NULL,
		payload TEXT NOT NULL, attachments TEXT NOT NULL, optimistic_display TEXT NOT NULL,
		composer_text TEXT, intent_sequence INTEGER NOT NULL, created_at INTEGER NOT NULL,
		state TEXT NOT NULL, attempted INTEGER NOT NULL DEFAULT 0, recovery_kind TEXT, recovery_reason TEXT)`);
	database
		.prepare(
			`INSERT INTO mutation_outbox (client_mutation_id, version, origin_client_id, target_ref, thread_id, method,
				payload, attachments, optimistic_display, composer_text, intent_sequence, created_at, state, attempted)
			 VALUES ('mutation-pre-instance', 1, NULL, ?, 'thread-1', 'turn/queue', '{}', '[]', 'null', NULL, 1, 1234, 'submitting', 0)`,
		)
		.run(TARGET);
	// The seeded row occupies the ref's sequence 1, so the allocation the
	// post-migration enqueue makes must continue past it - the same
	// sequence-survival assertion the pre-barrier migration test makes.
	database.prepare("INSERT INTO mutation_sequence (target_ref, last_sequence) VALUES (?, 1)").run(TARGET);

	openStorage();

	const existing = await storage.getOutbox("mutation-pre-instance");
	expect(existing?.instanceId).toBeUndefined();
	expect(rawRow("mutation_outbox", "mutation-pre-instance")).toMatchObject({ instance_id: null });

	const after = await storage.enqueueIntent({ ...intent("after the migration"), instanceId: "instance-new" });
	expect(after.intentSequence).toBe(2);
	expect(rawRow("mutation_outbox", after.clientMutationId)).toMatchObject({ instance_id: "instance-new" });
});

// The stuck-sending heal's storage rule: an accepted start or queue record
// whose turn left a bounded read's window is retired on a complete
// authoritative read, while a record accepted after that read began - and any
// record the daemon's pending projection never names (a note, a clear) - stays.
test("pruneUnlistedAccepted retires only old accepted turn records of the target", async () => {
	let now = 1000;
	storage = new MutationOutboxSQLite(port, {
		createMutationId: (() => {
			let next = 0;
			return () => `mutation-${++next}`;
		})(),
		now: () => now,
	});
	const send = await storage.enqueueIntent({
		...intent("left the window"),
		method: "turn/start",
		optimisticDisplay: { method: "turn/start", input: [{ type: "text", text: "left the window" }] },
	});
	await storage.settleReceipt(send.clientMutationId, "pending");
	now = 2000;
	const recent = await storage.enqueueIntent({
		...intent("accepted during the read"),
		method: "turn/start",
		optimisticDisplay: { method: "turn/start", input: [{ type: "text", text: "accepted during the read" }] },
	});
	await storage.settleReceipt(recent.clientMutationId, "pending");
	// An accepted note can retain a display copy (the web keeps one so a retry
	// lookup sees the save as pending), and the daemon's pending projection
	// never names a note: absence must not retire it.
	const note = await storage.enqueueIntent({
		...noteIntent("a note is never in the pending projection"),
		optimisticDisplay: { input: [{ type: "text", text: "a note is never in the pending projection" }] },
	});
	await storage.settleReceipt(note.clientMutationId, "pending");

	await expect(storage.pruneUnlistedAccepted(TARGET, 1500, new Set())).resolves.toEqual([send.clientMutationId]);
	expect(rawRow("mutation_optimistic", send.clientMutationId)).toBeUndefined();
	expect(rawRow("mutation_optimistic", recent.clientMutationId)).toBeDefined();
	expect(rawRow("mutation_optimistic", note.clientMutationId)).toBeDefined();
});

// RoboRev #996: acceptance is its own moment. A request enqueued before a read
// can have its pending receipt land after that read's snapshot, and the
// replacement client's read never saw the record - so pruning by enqueue time
// would drop a send the snapshot had no evidence about.
test("pruneUnlistedAccepted keeps a record accepted after the read began", async () => {
	let now = 1000;
	storage = new MutationOutboxSQLite(port, { createMutationId: () => "mutation-late", now: () => now });
	const send = await storage.enqueueIntent({
		...intent("enqueued before the read, accepted after it"),
		method: "turn/start",
		optimisticDisplay: { method: "turn/start", input: [{ type: "text", text: "late receipt" }] },
	});
	// The read starts at 1500 and snapshots without this record; the receipt
	// lands at 2000, still before the read's reconcile runs.
	now = 2000;
	await storage.settleReceipt(send.clientMutationId, "pending");

	await expect(storage.pruneUnlistedAccepted(TARGET, 1500, new Set())).resolves.toEqual([]);
	expect(rawRow("mutation_optimistic", send.clientMutationId)).toBeDefined();
});

test("pruneUnlistedAccepted leaves a submitting row alone", async () => {
	const queued = await storage.enqueueIntent(intent("still owed to the daemon"));
	await expect(storage.pruneUnlistedAccepted(TARGET, 9999, new Set())).resolves.toEqual([]);
	expect(rawRow("mutation_outbox", queued.clientMutationId)).toBeDefined();
});

test("pruneUnlistedAccepted keeps an accepted record the read actually named", async () => {
	storage = new MutationOutboxSQLite(port, { createMutationId: () => "mutation-named", now: () => 1000 });
	const send = await storage.enqueueIntent({
		...intent("named by the read, settlement failed"),
		method: "turn/start",
		optimisticDisplay: { method: "turn/start", input: [{ type: "text", text: "named" }] },
	});
	await storage.settleReceipt(send.clientMutationId, "pending");

	// The read named this id, so it is still pending on the daemon; a failed
	// settlement must not let the absence rule delete what the read proved.
	await expect(storage.pruneUnlistedAccepted(TARGET, 9999, new Set([send.clientMutationId]))).resolves.toEqual([]);
	expect(rawRow("mutation_optimistic", send.clientMutationId)).toBeDefined();
});

// RoboRev 998: an accepted record written by the previous schema has no
// accepted_at, and the prune's fence would exclude it forever - so exactly the
// rows this fix exists to heal could never retire. The migration backfills it
// from enqueue time, which is always earlier than any read after the upgrade.
test("pre-accepted_at accepted rows are backfilled so a later read can retire them", async () => {
	database.exec("DROP TABLE mutation_optimistic");
	database.exec(`CREATE TABLE mutation_optimistic (client_mutation_id TEXT PRIMARY KEY, version INTEGER NOT NULL,
		origin_client_id TEXT, target_ref TEXT NOT NULL, thread_id TEXT, instance_id TEXT, method TEXT NOT NULL,
		payload TEXT NOT NULL, attachments TEXT NOT NULL, optimistic_display TEXT NOT NULL,
		composer_text TEXT, intent_sequence INTEGER NOT NULL, created_at INTEGER NOT NULL,
		state TEXT NOT NULL, attempted INTEGER NOT NULL DEFAULT 0, unresolved_attempts INTEGER NOT NULL DEFAULT 0,
		stop_epoch_at_enqueue INTEGER NOT NULL DEFAULT 0, recovery_kind TEXT, recovery_reason TEXT)`);
	database
		.prepare(
			`INSERT INTO mutation_optimistic (client_mutation_id, version, target_ref, method, payload,
			 attachments, optimistic_display, intent_sequence, created_at, state)
			 VALUES (?, 1, ?, 'turn/start', '{}', '[]', '{}', 1, 900, 'accepted')`,
		)
		.run("mutation-old", TARGET);

	openStorage();

	expect(
		database.prepare("SELECT accepted_at FROM mutation_optimistic WHERE client_mutation_id = ?").get("mutation-old"),
	).toMatchObject({ accepted_at: 900 });
	await expect(storage.pruneUnlistedAccepted(TARGET, 1000, new Set())).resolves.toEqual(["mutation-old"]);
});

// RoboRev 999: the column addition and its backfill must commit together. A
// process that died between them would leave accepted_at present and every
// accepted row at 0, and the migration above would never run the backfill
// again - permanently excluding those rows from the prune.
test("a failed accepted_at backfill rolls the column back, so the next start migrates and heals", async () => {
	database.exec("DROP TABLE mutation_optimistic");
	database.exec(`CREATE TABLE mutation_optimistic (client_mutation_id TEXT PRIMARY KEY, version INTEGER NOT NULL,
		origin_client_id TEXT, target_ref TEXT NOT NULL, thread_id TEXT, instance_id TEXT, method TEXT NOT NULL,
		payload TEXT NOT NULL, attachments TEXT NOT NULL, optimistic_display TEXT NOT NULL,
		composer_text TEXT, intent_sequence INTEGER NOT NULL, created_at INTEGER NOT NULL,
		state TEXT NOT NULL, attempted INTEGER NOT NULL DEFAULT 0, unresolved_attempts INTEGER NOT NULL DEFAULT 0,
		stop_epoch_at_enqueue INTEGER NOT NULL DEFAULT 0, recovery_kind TEXT, recovery_reason TEXT)`);
	database
		.prepare(
			`INSERT INTO mutation_optimistic (client_mutation_id, version, target_ref, method, payload,
			 attachments, optimistic_display, intent_sequence, created_at, state)
			 VALUES (?, 1, ?, 'turn/start', '{}', '[]', '{}', 1, 900, 'accepted')`,
		)
		.run("mutation-old", TARGET);

	// The first start's backfill dies mid-migration (the constructor's UPDATE
	// goes through execSync, the bare-statement path).
	const originalExecSync = port.execSync;
	port.execSync = (sql: string) => {
		if (sql.includes("SET accepted_at = created_at")) throw new Error("disk unavailable");
		originalExecSync(sql);
	};
	expect(() => openStorage()).toThrow("disk unavailable");
	port.execSync = originalExecSync;
	// The rollback left the previous schema intact, so the next start retries
	// the whole migration instead of finding a column it never backfilled.
	expect(
		database
			.prepare("PRAGMA table_info(mutation_optimistic)")
			.all()
			.some((column) => column.name === "accepted_at"),
	).toBe(false);

	openStorage();

	await expect(storage.pruneUnlistedAccepted(TARGET, 1000, new Set())).resolves.toEqual(["mutation-old"]);
});
