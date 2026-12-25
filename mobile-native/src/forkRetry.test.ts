import type { Thread, ThreadForkParams, ThreadItem } from "@evener/appwire-client";
import { WireError } from "@evener/appwire-client";
import { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { expect, it } from "vitest";
import { startAside } from "./composerCommand";
import { createConversationService } from "./conversation/services/conversation";
import { DraftLibrary } from "./draftLibrary";
import { DraftRepository } from "./draftRepository";
import { ForkActions } from "./forkActions";
import { forkCheckpoints } from "./forkCheckpointRepository";
import { openSqliteSyncDouble } from "./sqliteSync.testkit";

const target = { instanceId: "instance", entryIndex: 7, preview: "selected" };
const lost = () => {
	throw new Error("socket closed");
};
const refuse = (data: Record<string, unknown>) => () => {
	throw new WireError("refused", -32000, data);
};

function thread(ref: string): Thread {
	return {
		id: ref,
		sessionId: ref,
		preview: "",
		ephemeral: false,
		modelProvider: "scripted",
		createdAt: 1,
		updatedAt: 1,
		status: { type: "idle" },
		cwd: "/owned",
		cliVersion: "test",
		source: "local",
		turns: [],
		evener: {
			ref,
			instanceId: "instance",
			queue: { revision: 0 },
			capabilities: {
				send: true,
				steer: false,
				interrupt: false,
				compact: false,
				clear: false,
				forkFromTurn: true,
				shutdown: false,
				changeModel: false,
				changeVisionModel: false,
				sharedNotes: false,
				queue: false,
				goal: false,
				rename: false,
			},
		},
	};
}

function phone() {
	const values = new Map<string, unknown>();
	let id = 0;
	const journal = forkCheckpoints("hub", "local:parent", {
		createId: () => String(++id),
		get: (key) => values.get(key),
		set: (key, value) => {
			values.set(key, value);
		},
		deleteIf: (key) => values.delete(key),
	});
	const drafts = new DraftLibrary(() => new DraftRepository(openSqliteSyncDouble().port));
	const sent: ThreadForkParams[] = [];
	let answer: () => void = () => {};
	let turns: NonNullable<Thread["turns"]> = [];
	/** A connection of its own, as a reconnect or a restarted app makes. */
	async function connect({ announces = true, ref = "local:parent" } = {}) {
		const client = new FakeClient();
		const initialize = client.initializeResult;
		if (!initialize) throw Error("FakeClient has no initialize result");
		client.scriptHandshake({
			...initialize,
			features: { ...initialize.features, ...(announces ? { threadForkIdempotency: true } : {}) },
		});
		client.on("thread/read", () => ({ thread: { ...thread(ref), turns } }));
		client.on("thread/fork", (params) => {
			sent.push(params);
			answer();
			return { thread: thread("local:child"), originalInput: "original" };
		});
		const service = createConversationService(client);
		const conversation = await service.open(ref);
		const actions = new ForkActions(
			journal,
			service,
			drafts,
			"hub",
			() => true,
			() => "instance",
		);
		return { service, actions, conversation };
	}
	return {
		journal,
		sent,
		connect,
		answerWith(next: () => void) {
			answer = next;
		},
		/** What the hub's next reads of the session return. */
		holds(next: typeof turns) {
			turns = next;
		},
	};
}

it("asks for an unanswered fork again under the same id, also after a restart", async () => {
	const app = phone();
	app.answerWith(lost);
	const before = await app.connect();
	expect(await before.actions.create(target)).toBeNull();
	expect(before.actions.canRepeat()).toBe(true);

	app.answerWith(() => {});
	const after = await app.connect();
	expect(after.actions.canRepeat()).toBe(true);
	expect(await after.actions.create(target)).toMatchObject({ ref: "local:child", input: "original" });
	expect(app.sent[0]?.clientMutationId).toBeTruthy();
	expect(app.sent[1]).toEqual(app.sent[0]);
	// The fork is known now, so the next press opens it.
	expect(after.actions.canRepeat()).toBe(false);
});

it("gives another message's fork an id of its own", async () => {
	const app = phone();
	app.answerWith(lost);
	const { actions } = await app.connect();
	await actions.create(target);
	await actions.create({ ...target, entryIndex: 9 });
	expect(app.sent[1]?.clientMutationId).toBeTruthy();
	expect(app.sent[1]?.clientMutationId).not.toBe(app.sent[0]?.clientMutationId);
});

it.each([{ mutationOutcome: "notAccepted" }, { mutationOutcome: "targetDeleted" }])(
	"forgets a request the hub refused for good: %j",
	async (data) => {
		const app = phone();
		app.answerWith(refuse(data));
		const { actions } = await app.connect();
		expect(await actions.create(target)).toBeNull();
		expect(app.journal.load()).toBeNull();
		expect(actions.getSnapshot()).toMatchObject({ pending: false, storageUnavailable: false });
		app.answerWith(() => {});
		await actions.create(target);
		expect(app.sent[1]?.clientMutationId).not.toBe(app.sent[0]?.clientMutationId);
	},
);

it("keeps the request when the answer settles nothing", async () => {
	const app = phone();
	app.answerWith(refuse({ mutationOutcome: "unknown", retryDisposition: "automatic" }));
	const { actions } = await app.connect();
	await actions.create(target);
	expect(actions.canRepeat()).toBe(true);
});

it("takes the same fork from two answers", async () => {
	const app = phone();
	const { actions: first } = await app.connect();
	const { actions: second } = await app.connect();
	const [a, b] = await Promise.all([first.create(target), second.create(target)]);
	expect([a?.ref, b?.ref]).toEqual(["local:child", "local:child"]);
	expect(app.sent[1]).toEqual(app.sent[0]);
});

it("neither sends an id to a hub without the feature nor repeats a request made there", async () => {
	const app = phone();
	app.answerWith(lost);
	const older = await app.connect({ announces: false });
	await older.actions.create(target);
	expect(app.sent[0]).not.toHaveProperty("clientMutationId");
	expect(older.actions.canRepeat()).toBe(false);

	const newer = await app.connect();
	expect(newer.actions.canRepeat()).toBe(false);
	expect(await newer.actions.create(target)).toBeNull();
	expect(app.sent).toHaveLength(1);
});

it("does not repeat a request on a hub that lost the feature", async () => {
	const app = phone();
	app.answerWith(lost);
	await (await app.connect()).actions.create(target);
	const { actions } = await app.connect({ announces: false });
	expect(actions.canRepeat()).toBe(false);
	expect(await actions.create(target)).toBeNull();
	expect(app.sent).toHaveLength(1);
});

it("asks for an unanswered aside again under the same id on the next connection", async () => {
	const app = phone();
	app.answerWith(lost);
	const ref = "local:aside-parent";
	await expect((await app.connect({ ref })).service.forkAside(null)).rejects.toThrow();
	app.answerWith(() => {});
	const { service } = await app.connect({ ref });
	await service.forkAside(null);
	await service.forkAside(null);
	expect(app.sent[0]?.clientMutationId).toBeTruthy();
	expect(app.sent[1]).toEqual(app.sent[0]);
	expect(app.sent[2]?.clientMutationId).not.toBe(app.sent[0]?.clientMutationId);
});

it("asks for an aside anew once a message reached the session, however far the agent got", async () => {
	const app = phone();
	app.answerWith(lost);
	const ref = "local:busy-aside-parent";
	const turn = (id: string, entries: number[], message = false) => ({
		id,
		itemsView: "full",
		status: "inProgress",
		items: entries.map((entry, index): ThreadItem => {
			const type = message && index === 0 ? "userMessage" : "agentMessage";
			return { id: `${id}:${entry}`, turnId: id, type, position: { entry, item: 0 }, text: `entry ${entry}` };
		}),
	});
	const ask = async () => {
		const { service, conversation } = await app.connect({ ref });
		await expect(startAside(service, conversation)).rejects.toThrow();
		expect(app.sent.at(-1)).toEqual({ ref, aside: true, clientMutationId: expect.any(String) });
		return app.sent.at(-1)?.clientMutationId;
	};
	app.holds([turn("t1", [1, 2], true)]);
	const first = await ask();
	// The next connection reads only the latest items, without the message.
	app.holds([turn("t1", [80, 81])]);
	expect(await ask()).toBe(first);
	app.holds([turn("t1", [80, 81]), turn("t2", [82], true)]);
	expect(await ask()).not.toBe(first);
});
