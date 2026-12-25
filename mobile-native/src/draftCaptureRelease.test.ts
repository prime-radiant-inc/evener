import { mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { afterEach, describe, expect, test, vi } from "vitest";
import type { ThreadReadResponse } from "@evener/appwire-client";
import { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import type { ConversationMutationContext } from "./conversation/state/conversationMutation";
import { DraftLibrary } from "./draftLibrary";
import { DraftRepository } from "./draftRepository";
import { NativeMutationRuntime, nativeMutationTargetKey } from "./nativeMutationRuntime";
import { releaseAdmittedCapture } from "./queuedMessageControls";
import { openSqliteSyncDouble } from "./sqliteSync.testkit";

vi.mock("expo-sqlite", () => ({ openDatabaseSync: vi.fn() }));
vi.mock("expo-crypto", async () => ({
	randomUUID: (await import("node:crypto")).randomUUID,
	getRandomValues: (array: Uint8Array) => array,
}));

const session = { hubId: "hub", sessionRef: "session" };
const resumed = { hubId: "hub", sessionRef: "resumed" };
const key = nativeMutationTargetKey(session.hubId, session.sessionRef);

const cleanups: Array<() => Promise<void>> = [];
afterEach(async () => {
	vi.useRealTimers();
	for (const cleanup of cleanups.splice(0).reverse()) await cleanup();
});

/** The phone's two databases on disk, and the app process over them. */
function phone() {
	const directory = mkdtempSync(join(process.env.EVENER_SCRATCH_DIR ?? tmpdir(), "draft-capture-"));
	let next = 0;
	const launch = () => {
		const drafts = openSqliteSyncDouble(join(directory, "drafts.sqlite"));
		const mutations = openSqliteSyncDouble(join(directory, "mutations.sqlite"));
		const storage = { refusesWrites: false };
		const { runSync } = drafts.port;
		drafts.port.runSync = (sql, ...params) => {
			if (storage.refusesWrites) throw new Error("database or disk is full");
			return runSync(sql, ...params);
		};
		const repository = new DraftRepository(drafts.port);
		const library = new DraftLibrary(() => repository);
		const runtime = new NativeMutationRuntime(mutations.port, {
			createMutationId: () => `mutation-${++next}`,
			setInterval: () => 1,
			clearInterval: () => {},
			releaseDraftCapture: (token) => library.releaseCapture(token),
		});
		return { drafts, mutations, storage, repository, library, runtime };
	};
	let app = launch();
	const kill = async () => {
		await app.runtime.stop();
		app.drafts.database.close();
		app.mutations.database.close();
	};
	cleanups.push(async () => {
		await kill();
		rmSync(directory, { recursive: true });
	});
	return {
		get app() {
			return app;
		},
		/** Another connection holds the draft database, so SQLite itself refuses. */
		lockDrafts() {
			const other = openSqliteSyncDouble(join(directory, "drafts.sqlite")).database;
			other.exec("BEGIN EXCLUSIVE");
			return { unlock: () => other.close() };
		},
		async relaunch() {
			await kill();
			app = launch();
		},
	};
}
type Phone = ReturnType<typeof phone>;

function admit(p: Phone, text: string, context: ConversationMutationContext) {
	return p.app.runtime.submit({
		hubId: "hub",
		targetRef: "session",
		threadId: "thread",
		instanceId: "instance",
		kind: "send",
		input: [{ type: "text", text }],
		...context,
	});
}

/** Send commits the message to the outbox, and the app dies before the draft
 * learns of it. */
async function dieAfterAdmission(p: Phone, text = "m1") {
	const document = p.app.library.open(session);
	document.edit(text);
	await new Promise<void>((admitted, failed) => {
		void document.submit(async (sent, _images, context) => {
			await admit(p, sent, context).then(() => admitted(), failed);
			return new Promise<boolean>(() => {});
		});
	});
	await p.relaunch();
	expect(p.app.repository.read(session)).toMatchObject({ draft: "", unconfirmed: text });
}

function hub(projectionState: "reflected" | "pending" = "reflected") {
	const client = new FakeClient("ready");
	client.on("turn/start", (params) => ({
		turn: { id: "turn", status: "inProgress", items: [], itemsView: "default" } as never,
		receipt: {
			clientMutationId: String((params as { clientMutationId?: string }).clientMutationId),
			disposition: "applied",
			threadId: "thread",
			projectionState,
		} as never,
	}));
	return client;
}

function read(ref = "session", recorded: string[] = []): ThreadReadResponse {
	return {
		thread: {
			id: "thread",
			status: { type: "idle" },
			turns: recorded.map((clientMutationId) => ({
				id: `turn-${clientMutationId}`,
				status: "completed",
				itemsView: "default",
				items: [{ id: "item", type: "userMessage", clientMutationId, content: [] }],
			})),
			evener: { ref, instanceId: "instance", mutationStateAuthoritative: true, queue: { revision: 0 } },
		},
	} as unknown as ThreadReadResponse;
}

/** What a session's settle read does on a live connection, screen or not. */
async function settle(p: Phone, client: FakeClient, response = read()) {
	const { runtime } = p.app;
	await runtime.start();
	runtime.registerTarget("hub", "session", client);
	const lease = runtime.beginAuthoritativeRead("hub", "session", client);
	if (!lease) throw new Error("no read lease");
	return runtime.reconcileAuthoritativeRead(lease, response);
}
const rows = async (p: Phone) => {
	const { outbox, optimistic, recovery } = await p.app.runtime.read(key);
	return [...outbox, ...optimistic, ...recovery];
};
const cleared = { draft: "", unconfirmed: null };

describe("a send the app died on before the draft confirmed it", () => {
	test.each(["reflected", "pending"] as const)(
		"releases the draft of a session no screen has open when the hub answers %s",
		async (projectionState) => {
			const p = phone();
			await dieAfterAdmission(p);
			await settle(p, hub(projectionState));
			await vi.waitFor(async () => expect((await p.app.runtime.read(key)).outbox).toEqual([]));
			expect(p.app.repository.read(session)).toEqual(cleared);
			// The composer the person opens next can send.
			const sent = vi.fn(async () => true);
			const document = p.app.library.open(session);
			document.edit("m2");
			await document.submit(sent);
			expect(sent).toHaveBeenCalledOnce();
		},
	);

	test("releases the draft an open screen holds, beside newer typing", async () => {
		const p = phone();
		await dieAfterAdmission(p);
		const document = p.app.library.open(session);
		document.edit("newer");
		await settle(p, hub());
		await vi.waitFor(async () => expect(await rows(p)).toEqual([]));
		expect(document.getSnapshot().record).toMatchObject({ draft: "newer", unconfirmed: null });
		expect(p.app.repository.read(session)).toEqual({ draft: "newer", unconfirmed: null });
	});

	test("releases the draft when the transcript, not a reply, settles the message", async () => {
		const p = phone();
		await dieAfterAdmission(p);
		const [row] = await rows(p);
		const client = new FakeClient("ready");
		await settle(p, client, read("session", [row.clientMutationId]));
		expect(await rows(p)).toEqual([]);
		expect(client.calls).toEqual([]);
		expect(p.app.repository.read(session)).toEqual(cleared);
	});

	test("releases the draft that stayed with the old session when a resume moved the message", async () => {
		const p = phone();
		await dieAfterAdmission(p);
		const [row] = await rows(p);
		p.app.runtime.storage.retarget(key, {
			ref: nativeMutationTargetKey(resumed.hubId, resumed.sessionRef),
			wireRef: resumed.sessionRef,
		});
		await p.app.runtime.settleIdentities([row.clientMutationId]);
		expect(await p.app.runtime.storage.listOutbox()).toEqual([]);
		expect(p.app.repository.read(session)).toEqual(cleared);
	});

	test("keeps the message while the draft storage refuses, and settles both once it works", async () => {
		vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
		const p = phone();
		await dieAfterAdmission(p);
		const [row] = await rows(p);
		const recorded = read("session", [row.clientMutationId]);
		p.app.storage.refusesWrites = true;
		await expect(settle(p, hub(), recorded)).rejects.toThrow();
		expect(await rows(p)).toHaveLength(1);
		// A death in between loses nothing: the next launch settles it.
		await p.relaunch();
		expect(p.app.repository.read(session).unconfirmed).toBe("m1");
		await settle(p, hub(), recorded);
		expect(await rows(p)).toEqual([]);
		expect(p.app.repository.read(session)).toEqual(cleared);
	});

	test("survives a death between the released draft and the settled message", async () => {
		const p = phone();
		await dieAfterAdmission(p);
		const [row] = await rows(p);
		p.app.library.releaseCapture(row.draftCaptureToken ?? "");
		await p.relaunch();
		expect(await rows(p)).toHaveLength(1);
		await settle(p, hub(), read("session", [row.clientMutationId]));
		expect(await rows(p)).toEqual([]);
		expect(p.app.repository.read(session)).toEqual(cleared);
	});

	test("reads a draft that failed to load again before it releases it, so newer typing stays", async () => {
		vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
		const p = phone();
		await dieAfterAdmission(p);
		p.app.library.open(session).edit("newer");
		await p.relaunch();
		const reading = vi.spyOn(p.app.repository, "read").mockImplementationOnce(() => {
			throw new Error("disk i/o error");
		});
		const document = p.app.library.open(session);
		expect(document.getSnapshot().loaded).toBe(false);
		const [row] = await rows(p);
		await settle(p, hub(), read("session", [row.clientMutationId]));
		expect(reading.mock.calls.length).toBeGreaterThan(1);
		expect(p.app.repository.read(session)).toEqual({ draft: "newer", unconfirmed: null });
		expect(document.getSnapshot().record.draft).toBe("newer");
	});

	test.each([
		["text that is no JSON", "UPDATE drafts SET composer = '{'"],
		["a value of another shape", "UPDATE drafts SET released_recovery_ids = '5'"],
		[
			"images this app does not know",
			'INSERT INTO draft_image_sets VALUES (\'hub\', \'session\', \'[{"id":"a","marker":1,"mediaType":"video/x"}]\', \'[]\')',
		],
		[
			"an image whose bytes are gone",
			'INSERT INTO draft_image_sets VALUES (\'hub\', \'session\', \'[{"id":"a","marker":1,"mediaType":"image/png"}]\', \'[]\')',
		],
	])("settles the message, and sends the next, when the draft holds %s", async (_damage, sql) => {
		const p = phone();
		await dieAfterAdmission(p);
		p.app.drafts.database.exec(sql);
		const damaged = p.app.drafts.database.prepare("SELECT * FROM drafts").all();
		await admit(p, "m2", {});
		const [first, second] = await rows(p);
		const client = hub();
		await settle(p, client, read("session", [first.clientMutationId]));
		await vi.waitFor(async () => expect(await rows(p)).toEqual([]));
		expect(client.calls.map(({ params }) => (params as { clientMutationId?: string }).clientMutationId)).toEqual([
			second.clientMutationId,
		]);
		// What the app cannot understand it leaves as it was.
		expect(p.app.drafts.database.prepare("SELECT * FROM drafts").all()).toEqual(damaged);
	});

	test("keeps the message while the draft database is locked, and settles both once it is free", async () => {
		vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
		const p = phone();
		await dieAfterAdmission(p);
		const [row] = await rows(p);
		const recorded = read("session", [row.clientMutationId]);
		const other = p.lockDrafts();
		await expect(settle(p, hub(), recorded)).rejects.toThrow();
		expect(await rows(p)).toHaveLength(1);
		other.unlock();
		await settle(p, hub(), recorded);
		expect(await rows(p)).toEqual([]);
		expect(p.app.repository.read(session)).toEqual(cleared);
	});

	test("releases the draft as the session opens, before anything could be sent", async () => {
		const p = phone();
		await dieAfterAdmission(p);
		const document = p.app.library.open(session);
		await releaseAdmittedCapture(p.app.runtime, key, document);
		expect(document.getSnapshot().record.unconfirmed).toBeNull();
		expect(p.app.repository.read(session)).toEqual(cleared);
		expect(await rows(p)).toHaveLength(1);
	});
});

test("a capture no message matches stays for the person, through an opening and a settlement", async () => {
	const p = phone();
	await dieAfterAdmission(p);
	const uncertain = { draft: "", unconfirmed: "other", unconfirmedCaptureToken: "no-row" };
	p.app.repository.write(session, uncertain);
	const document = p.app.library.open(session);
	await releaseAdmittedCapture(p.app.runtime, key, document);
	const [row] = await rows(p);
	await settle(p, hub(), read("session", [row.clientMutationId]));
	expect(await rows(p)).toEqual([]);
	expect(p.app.repository.read(session)).toEqual(uncertain);
});

test("a resent recovery keeps its capture for its own receipt", async () => {
	const p = phone();
	await dieAfterAdmission(p);
	const [row] = await rows(p);
	const captured = {
		...p.app.repository.read(session),
		unconfirmedComposer: { recoveryIds: ["source"] },
	};
	p.app.repository.write(session, captured);
	const document = p.app.library.open(session);
	await releaseAdmittedCapture(p.app.runtime, key, document);
	await settle(p, hub(), read("session", [row.clientMutationId]));
	expect(await rows(p)).toEqual([]);
	expect(p.app.repository.read(session)).toEqual(captured);
});
