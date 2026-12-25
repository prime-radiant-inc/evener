import type { QueueState, ThreadCapabilities, ThreadModel } from "@evener/appwire-client";
import { type PendingTurnEntry, reconcilePendingEntries } from "@evener/appwire-client/state/mutation";
import { describe, expect, it } from "vitest";
import {
	type GhostSource,
	ghostActionTarget,
	ghosts,
	steeringWithQueue,
	type RecoveryGhostRow,
	shownGhosts,
	whatCanActNow,
} from "./ghosts";
import { sendAction } from "./sendAction";

const caps = (over: Partial<ThreadCapabilities> = {}): ThreadCapabilities => ({
	send: true,
	steer: true,
	interrupt: true,
	compact: true,
	clear: true,
	forkFromTurn: true,
	shutdown: true,
	changeModel: true,
	changeVisionModel: true,
	queue: true,
	goal: true,
	sharedNotes: true,
	rename: true,
	...over,
});
const queue = (texts: string[], over: Partial<QueueState> = {}): QueueState => ({
	revision: 3,
	depth: texts.length,
	ids: texts.map((_, index) => `queue_${index + 1}`),
	texts,
	preview: texts.map((text) => text.split("\n")[0] ?? ""),
	...over,
});
const session = (type: string, texts: string[] = [], over: Partial<GhostSource> = {}): GhostSource => ({
	status: { type },
	capabilities: caps(),
	queue: queue(texts),
	turns: [],
	...over,
});
const pending = (over: Partial<PendingTurnEntry> = {}): PendingTurnEntry => ({
	id: "cmid-1",
	ref: "ref-1",
	method: "send",
	text: "hello",
	imageCount: 0,
	fileCount: 0,
	skillNames: [],
	state: "submitting",
	source: "outbox",
	fromThisClient: true,
	...over,
});
const unsent = (text: string, sentText = text) => ({ text, sentText });
const row = (over: Partial<RecoveryGhostRow> = {}): RecoveryGhostRow => ({
	clientMutationId: "cmid-9",
	status: "rejected",
	reason: "daemon refused",
	text: "recover this message",
	actions: ["restore", "discard"],
	...over,
});

describe("queued messages (spec 8.5)", () => {
	it("lists the queue oldest first, with Steer now while the agent works", () => {
		const list = ghosts(session("active", ["first", "second"]), [], null, [], true);
		expect(list.map((ghost) => ghost.text)).toEqual(["first", "second"]);
		expect(list[0]).toMatchObject({
			state: "queued",
			caption: "Queued · sends when this turn ends",
			buttons: ["steerNow"],
			menu: ["edit", "cancel"],
			origin: { kind: "queue", entry: { index: 0, id: "queue_1" } },
		});
	});

	it("leaves out a queued message the transcript holds, and shows it again once it does not", () => {
		const holding = (clientMutationId?: string): ThreadModel["turns"] => [
			{
				id: "t1",
				status: "inProgress",
				items: [{ id: "i1", turnId: "t1", type: "userMessage", text: "same words", clientMutationId }],
			},
		];
		// The third entry comes from a daemon that names no submission for it.
		const at = session("active", ["same words", "same words", "same words"]);
		const waiting = { ...at, queue: { ...at.queue, clientMutationIds: ["m1", "m2", ""] } } as GhostSource;
		const entries = (turns: ThreadModel["turns"]) =>
			ghosts({ ...waiting, turns }, [], null, [], true).map(({ origin }) => origin.kind === "queue" && origin.entry);
		expect(entries(holding("m1"))).toEqual([
			{ index: 1, id: "queue_2" },
			{ index: 2, id: "queue_3" },
		]);
		const all = [
			{ index: 0, id: "queue_1" },
			{ index: 1, id: "queue_2" },
			{ index: 2, id: "queue_3" },
		];
		expect(entries([])).toEqual(all);
		expect(entries(holding())).toEqual(all);
	});

	it("offers no Steer now to a harness that can't steer", () => {
		const [ghost] = ghosts(session("active", ["first"], { capabilities: caps({ steer: false }) }), [], null, [], true);
		expect(ghost?.buttons).toEqual([]);
		expect(ghost?.menu).toEqual(["edit", "cancel"]);
	});

	it("shows the queue of a session at rest as queued, held by no Stop, with Send now and Cancel", () => {
		for (const status of ["idle", "systemError"]) {
			const [ghost] = ghosts(session(status, ["first"]), [], null, [], true);
			expect(ghost).toMatchObject({ state: "queued", buttons: ["sendNow", "cancel"] });
		}
	});

	it("offers no Send now for a queue behind a question, which runs next on its own", () => {
		const [ghost] = ghosts(session("awaiting", ["first"]), [], null, [], true);
		expect(ghost?.state).toBe("queued");
		expect(ghost?.buttons).toEqual([]);
	});

	it("shows what a stopped session accepted, whoever sent it, with nothing to press", () => {
		const held = (id: string, over: Partial<PendingTurnEntry>) =>
			pending({ id, text: id, state: "held", source: "authoritative", ...over });
		const list = ghosts(
			session("notLoaded", ["queued"], { capabilities: caps({ steer: false, interrupt: false }) }),
			[
				held("own", {}),
				held("another client's", { fromThisClient: false }),
				held("steer", { method: "steer", fromThisClient: false }),
			],
			null,
			[],
			true,
		);
		expect(list.map((ghost) => ghost.text).sort()).toEqual(["another client's", "own", "queued", "steer"]);
		// Nothing is sending, and no Stop held these.
		expect(list.map((ghost) => ghost.state)).not.toContain("sending");
		expect(list.map((ghost) => ghost.state)).not.toContain("held");
		expect(list.flatMap((ghost) => [...ghost.buttons, ...ghost.menu])).toEqual([]);
	});

	it("shows a start behind a parked message as going with the next turn, and lets the next Send run ahead", () => {
		const start = {
			clientMutationId: "start",
			method: "turn/start",
			input: [{ type: "text", text: "start" }],
			executionState: "accepted",
			projectionState: "pending",
		} as const;
		const shown = (type: string, texts: string[]) => {
			const at = session(type, texts);
			const model = { ...at, turns: [], pendingMutations: [start] } as unknown as ThreadModel;
			const entries = reconcilePendingEntries("ref-1", [], model, new Map([["start", 1]]), () => true);
			const ghost = ghosts(at, entries, null, [], true).find(({ origin }) => origin.kind === "pending");
			return { state: ghost?.state, actions: ghost?.buttons, send: sendAction(at, entries, true) };
		};
		expect(shown("idle", ["parked"])).toEqual({ state: "queued", actions: [], send: "send" });
		expect(shown("active", ["queued"])).toEqual({ state: "sending", actions: [], send: "queue" });
		expect(shown("idle", [])).toEqual({ state: "sending", actions: [], send: "queue" });
	});

	it("shows a start whose turn ended as over, whoever sent it, with nothing to press", () => {
		const ended = (id: string, over: Partial<PendingTurnEntry>) =>
			pending({ id, text: id, state: "ended", source: "authoritative", ...over });
		for (const status of ["idle", "notLoaded"]) {
			const list = ghosts(
				session(status),
				[ended("own", {}), ended("another client's", { fromThisClient: false })],
				null,
				[],
				true,
			);
			expect(list).toMatchObject([
				{ text: "own", state: "ended", buttons: [], menu: [] },
				{ text: "another client's", state: "ended", buttons: [], menu: [] },
			]);
		}
	});

	it("offers no Send now for a parked queue a harness can't steer", () => {
		const [ghost] = ghosts(session("idle", ["first"], { capabilities: caps({ steer: false }) }), [], null, [], true);
		expect(ghost).toMatchObject({ state: "queued", buttons: ["cancel"] });
	});

	it("can't act on an entry the daemon gave no id, or edit an image-only one", () => {
		const noIds = session("active", ["first"], { queue: queue(["first"], { ids: [] }) });
		expect(ghosts(noIds, [], null, [], true)[0]).toMatchObject({ buttons: [], menu: [] });
		const imageOnly = session("active", [""], { queue: queue([""], { preview: ["[image]"] }) });
		expect(ghosts(imageOnly, [], null, [], true)[0]).toMatchObject({ text: "[image]", menu: ["cancel"] });
	});
});

describe("queued messages this phone is steering with", () => {
	it("shows a promoted message once, as its steer, and the rest of the queue as queued", () => {
		const promote = pending({ method: "promote", text: "first", queueEntryId: "queue_1" });
		const list = ghosts(session("active", ["first", "second"]), [promote], null, [], true);
		expect(list.map((ghost) => [ghost.text, ghost.state])).toEqual([
			["second", "queued"],
			["first", "sending"],
		]);
	});

	it("shows a drained queue once, as its steer", () => {
		const drain = pending({ method: "drain", text: "first\nsecond", queueRevision: 3 });
		const list = ghosts(session("active", ["first", "second"]), [drain], null, [], true);
		expect(list.map((ghost) => ghost.state)).toEqual(["sending"]);
	});

	it("shows what was queued after the queue a drain took", () => {
		const drain = pending({ method: "drain", text: "first", state: "accepted", queueRevision: 3 });
		const list = ghosts(
			session("active", ["later"], { queue: queue(["later"], { revision: 4 }) }),
			[drain],
			null,
			[],
			true,
		);
		expect(list.map((ghost) => [ghost.text, ghost.state])).toEqual([
			["first", "steering"],
			["later", "queued"],
		]);
	});

	it("offers no Send now for a held drain whose queue has changed since", () => {
		const drain = pending({ method: "drain", text: "first", state: "canceled", queueRevision: 3 });
		const moved = session("idle", ["first", "later"], { queue: queue(["first", "later"], { revision: 4 }) });
		const held = ghosts(moved, [drain], null, [], true).find((ghost) => ghost.origin.kind === "pending");
		expect(held).toMatchObject({ state: "held", buttons: ["cancel"] });
		expect(held?.note).toBeDefined();
		const unmoved = ghosts(session("idle", ["first"]), [drain], null, [], true);
		expect(unmoved).toEqual([expect.objectContaining({ state: "held", buttons: ["sendNow", "cancel"] })]);
		// Before the session loads nothing says the queue moved: Send now stays,
		// and the hub refuses a stale one.
		expect(ghosts(null, [drain], null, [], true)).toEqual([
			expect.objectContaining({ state: "held", buttons: ["sendNow", "cancel"] }),
		]);
	});

	it("says whether this phone is steering with the queue it shows, held or on its way", () => {
		const shown = session("active", ["first", "second"]);
		const promote = pending({ method: "promote", queueEntryId: "queue_1" });
		const drain = pending({ method: "drain", queueRevision: 3, state: "canceled" });
		expect(steeringWithQueue(shown, [promote])).toBe(true);
		expect(steeringWithQueue(shown, [drain])).toBe(true);
		// A promote whose message has left the queue, a drain of a queue since
		// changed, and another client's steer leave the queue to Steer all now.
		expect(steeringWithQueue(shown, [pending({ method: "promote", queueEntryId: "queue_9" })])).toBe(false);
		expect(steeringWithQueue(shown, [pending({ method: "drain", queueRevision: 2 })])).toBe(false);
		expect(steeringWithQueue(shown, [{ ...promote, fromThisClient: false }])).toBe(false);
		expect(steeringWithQueue(null, [promote])).toBe(false);
	});

	it("keeps the queue another client is steering with", () => {
		const promote = pending({ method: "promote", queueEntryId: "queue_1", fromThisClient: false });
		const drain = pending({ id: "cmid-2", method: "drain", fromThisClient: false });
		const list = ghosts(session("active", ["first", "second"]), [promote, drain], null, [], true);
		expect(list.map((ghost) => ghost.state)).toEqual(["queued", "queued"]);
	});

	it("names the queued messages a refused steer was for, and offers only Discard", () => {
		const refused = row({ text: "", queuedText: "first", actions: ["discard"], reason: "queue entry changed" });
		const [ghost] = ghosts(null, [], null, [refused], true);
		expect(ghost).toMatchObject({
			text: "first",
			caption: "Couldn't steer with this · queue entry changed",
			buttons: ["discard"],
		});
	});
});

describe("a promotion that was not accepted", () => {
	const live = (type: string, texts: string[]) =>
		session(type, texts, { servingFacts: { servedFrom: "live-daemon", asOf: "2026-11-08T20:00:00Z" } });
	const promotion = (over: Partial<RecoveryGhostRow> = {}) =>
		row({ text: "", queuedText: "first", actions: ["discard"], promotedEntryId: "queue_1", ...over });
	const refused = promotion();
	const unconfirmed = promotion({ unconfirmed: true });
	const keys = (list: ReturnType<typeof ghosts>) => list.map((ghost) => ghost.key);

	it.each([
		["refused", refused],
		["unconfirmed", unconfirmed],
	])("shows its message once, as the queue's, while the entry waits: %s", (_name, recovery) => {
		for (const status of ["active", "idle"])
			expect(keys(ghosts(live(status, ["first", "second"]), [], null, [recovery], true))).toEqual([
				"queue:queue_1",
				"queue:queue_2",
			]);
	});

	it.each([
		["refused", refused],
		["unconfirmed", unconfirmed],
	])("shows its message once while no daemon runs and the saved journal still queues it: %s", (_name, recovery) => {
		const stopped = session("notLoaded", ["first"], { servingFacts: { servedFrom: "saved-index" } });
		expect(keys(ghosts(stopped, [], null, [recovery], true))).toEqual(["queue:queue_1"]);
	});

	it("shows its message once, as the steer, when it is promoted again", () => {
		const again = pending({ method: "promote", text: "first", queueEntryId: "queue_1" });
		expect(keys(ghosts(live("active", ["first"]), [again], null, [unconfirmed], true))).toEqual(["pending:cmid-1"]);
	});

	it.each([
		["refused", refused],
		["unconfirmed", unconfirmed],
	])("comes back with its controls once the entry has left the queue: %s", (state, recovery) => {
		const list = ghosts(live("active", []), [], null, [recovery], true);
		expect(list).toMatchObject([{ key: "recovery:cmid-9", state: state }]);
		expect(list[0].buttons).toContain("discard");
	});

	it("keeps a row that names no entry, and one for another entry", () => {
		const list = ghosts(
			live("active", ["first"]),
			[],
			null,
			[row({ clientMutationId: "own-text" }), promotion({ promotedEntryId: "queue_9" })],
			true,
		);
		expect(keys(list)).toEqual(["queue:queue_1", "recovery:own-text", "recovery:cmid-9"]);
	});

	it.each<[string, GhostSource, boolean]>([
		[
			"a held queue beside a journal the hub could not read",
			session("notLoaded", ["first"], { servingFacts: { servedFrom: "saved-index" }, waitingInputUnknown: true }),
			true,
		],
		[
			"history that stands in for a failed read",
			session("notLoaded", ["first"], {
				servingFacts: { servedFrom: "saved-index", fallbackReason: "live-read-failed" },
			}),
			true,
		],
		[
			"a saved read under a later status",
			session("active", ["first"], { servingFacts: { servedFrom: "saved-index" } }),
			true,
		],
		["an answer of unknown origin", session("active", ["first"]), true],
		["a session that shut down since", live("notLoaded", ["first"]), true],
		["a connection that is down", live("active", ["first"]), false],
		[
			"a saved journal while the connection is down",
			session("notLoaded", ["first"], { servingFacts: { servedFrom: "saved-index" } }),
			false,
		],
	])("takes no proof from %s", (_name, source, connected) => {
		expect(keys(ghosts(source, [], null, [unconfirmed], connected))).toEqual(["queue:queue_1", "recovery:cmid-9"]);
	});
});

describe("messages on their way", () => {
	it("shows your steer until the agent picks it up, and your sends until they are reflected", () => {
		const list = ghosts(
			session("active", ["queued"]),
			[
				pending({ id: "a", method: "send", state: "submitting", text: "sent" }),
				pending({ id: "b", method: "promote", state: "accepted", text: "steered" }),
			],
			null,
			[],
			true,
		);
		expect(list.map((ghost) => [ghost.state, ghost.text])).toEqual([
			["steering", "steered"],
			["queued", "queued"],
			["sending", "sent"],
		]);
		// Each state says its own caption.
		expect(new Set(list.map((ghost) => ghost.caption)).size).toBe(list.length);
		for (const ghost of list) expect(ghost.caption).not.toBe("");
	});

	it("shows what the session holds, whichever client sent it, with nothing to press", () => {
		const others = (state: PendingTurnEntry["state"], method: PendingTurnEntry["method"]) =>
			pending({ id: `${method}-${state}`, method, state, source: "authoritative", fromThisClient: false });
		const list = ghosts(
			session("active"),
			[
				others("accepted", "steer"),
				others("claimed", "steer"),
				others("accepted", "send"),
				others("submitting", "send"),
			],
			null,
			[],
			true,
		);
		expect(list.map((ghost) => [ghost.key, ghost.state])).toEqual([
			["pending:steer-accepted", "steering"],
			["pending:steer-claimed", "steering"],
			["pending:send-accepted", "sending"],
		]);
		expect(list.flatMap((ghost) => [...ghost.buttons, ...ghost.menu])).toEqual([]);
		// It is with the session already, so this phone's connection says
		// nothing about it.
		expect(ghosts(session("active"), [others("accepted", "send")], null, [], false)[0]?.caption).toBe(list[2]?.caption);
	});

	it("says the next turn takes a steer with no turn to join, as one a Stop parked", () => {
		for (const fromThisClient of [true, false]) {
			const steer = pending({ method: "steer", state: "accepted", source: "authoritative", fromThisClient });
			const [parked] = ghosts(session("idle"), [steer], null, [], true);
			const [resumes] = ghosts(session("notLoaded"), [{ ...steer, state: "held" }], null, [], true);
			const [joins] = ghosts(session("active"), [steer], null, [], true);
			expect(parked?.state).toBe("steering");
			expect(parked?.caption).toBe(resumes?.caption);
			expect(parked?.caption).not.toBe(joins?.caption);
		}
	});

	it("names the ACP steering boundary while leaving native steering copy untouched", () => {
		const steer = pending({ id: "acp-steer", method: "steer", state: "accepted", text: "steered" });
		const acp = ghosts(session("active", [], { harness: "pi" }), [steer], null, [], true);
		expect(acp[0]?.caption).toBe("Steering · sends when this turn ends");
		const native = ghosts(session("active"), [steer], null, [], true);
		expect(native[0]?.caption).toBe("Steering · arrives at the next step");
		const parked = ghosts(session("idle", [], { harness: "pi" }), [steer], null, [], true);
		expect(parked[0]?.caption).toBe("Steering · sends with the next turn");
	});

	it("asks you to check a send whose answer was lost", () => {
		const [ghost] = ghosts(session("idle"), [pending({ state: "blockedUnknown" })], null, [], true);
		expect(ghost).toMatchObject({
			state: "unconfirmed",
			caption: "Couldn't confirm this was sent",
			buttons: ["check", "discard"],
		});
	});
});

describe("messages that didn't make it (spec 14)", () => {
	it("keeps an unconfirmed send with Check and Discard, and Edit on tap", () => {
		const [ghost] = ghosts(session("idle"), [], unsent("maybe sent"), [], true);
		expect(ghost).toMatchObject({
			state: "unconfirmed",
			text: "maybe sent",
			buttons: ["check", "discard"],
			menu: ["edit"],
			origin: { kind: "draft" },
		});
	});

	it("shows one ghost for a send both the draft and the outbox hold, with the outbox's state", () => {
		// The draft keeps a send uncertain until the store confirms it, and the
		// outbox holds the same send once it is admitted: a binding change
		// between the two, or a crash, leaves both.
		const draft = unsent("look at [image 1]", "look at (attached image 1: a.png)");
		const held = (state: PendingTurnEntry["state"]) =>
			ghosts(
				session("idle"),
				[pending({ id: "a", text: "look at  (attached image 1: a.png)", imageCount: 1, state })],
				draft,
				[],
				true,
			);
		// Still on its way: nothing to do yet, like any send in flight. Discard
		// here would read as cancelling a send that will still land.
		expect(held("submitting")).toEqual([
			expect.objectContaining({
				state: "sending",
				text: "look at [image 1]",
				buttons: [],
				menu: [],
				// The ghost stands in for outbox row "a": its origin carries the id
				// so Discard can clear both.
				origin: { kind: "draft", clientMutationId: "a" },
			}),
		]);
		// The outbox lost track of it: the draft's actions are yours again.
		expect(held("blockedUnknown")).toEqual([
			expect.objectContaining({
				state: "unconfirmed",
				text: "look at [image 1]",
				buttons: ["check", "discard"],
				menu: ["edit"],
				origin: { kind: "draft", clientMutationId: "a" },
			}),
		]);
		// The outbox row is gone and the draft still doesn't know.
		expect(ghosts(session("idle"), [], draft, [], true)).toEqual([
			expect.objectContaining({ state: "unconfirmed", buttons: ["check", "discard"], menu: ["edit"] }),
		]);
	});

	it("binds the draft to its newest matching send, after an Edit and a resend of the same words", () => {
		// "ok" went out unconfirmed, Edit put it back, and it was sent again:
		// the draft's uncertainty is about the second send.
		const list = ghosts(
			session("idle"),
			[
				pending({ id: "first", text: "ok", state: "blockedUnknown", createdAt: 1 }),
				pending({ id: "second", text: " ok ", state: "submitting", createdAt: 2 }),
			],
			unsent("ok"),
			[],
			true,
		);
		expect(list.map((ghost) => [ghost.key, ghost.state])).toEqual([
			["pending:first", "unconfirmed"],
			["draft:unconfirmed", "sending"],
		]);
	});

	it("keeps a different message from the outbox as its own ghost", () => {
		const list = ghosts(
			session("idle"),
			[pending({ id: "a", text: "something else" })],
			unsent("maybe sent"),
			[],
			true,
		);
		expect(list.map((ghost) => ghost.text)).toEqual(["something else", "maybe sent"]);
	});

	it("keeps parked replacement work distinct from an identical pending send", () => {
		const list = ghosts(
			session("idle"),
			[pending({ id: "unrelated", text: "same words", state: "blockedUnknown" })],
			null,
			[],
			true,
			undefined,
			[{ id: "park-a", ...unsent("same words") }],
		);
		expect(list.map((ghost) => [ghost.key, ghost.origin.kind])).toEqual([
			["pending:unrelated", "pending"],
			["draft:parked:park-a", "parked"],
		]);
		expect(list[1]).toMatchObject({
			state: "parked",
			text: "same words",
			buttons: ["discard"],
			menu: ["edit"],
			origin: { kind: "parked", parkId: "park-a" },
		});
	});

	it("says why the hub refused a message, and offers Edit only when it can come back", () => {
		expect(ghosts(session("idle"), [], null, [row()], true)[0]).toMatchObject({
			state: "refused",
			caption: "Couldn't send this · daemon refused",
			buttons: ["edit", "discard"],
		});
		expect(ghosts(session("idle"), [], null, [row({ actions: ["discard"] })], true)[0]?.buttons).toEqual(["discard"]);
		expect(ghosts(session("idle"), [], null, [row({ reason: undefined })], true)[0]?.caption).toBe(
			"Couldn't send this",
		);
	});

	it("says why a refused message that carried an image can't come back, and only then", () => {
		const withImage = row({ actions: ["discard"], carriesAttachments: true });
		expect(ghosts(session("idle"), [], null, [withImage], true)[0]).toMatchObject({
			buttons: ["discard"],
			note: "This message carried an image, so it can't be restored to the draft here.",
		});
		expect(ghosts(session("idle"), [], null, [row()], true)[0]?.note).toBeUndefined();
	});

	it("gives a message back whose session is gone, with nothing left to check", () => {
		for (const connected of [true, false])
			expect(ghosts(null, [], null, [row({ status: "orphaned", reason: undefined })], connected)[0]).toMatchObject({
				state: "refused",
				buttons: ["edit", "discard"],
				menu: [],
			});
	});

	it("shows the steers a running turn takes above messages queued before them, in the session's order", () => {
		const accepted = (id: string, method: string, turnId?: string) => ({
			clientMutationId: id,
			method,
			input: [{ type: "text", text: id }],
			executionState: "accepted",
			projectionState: "pending",
			...(turnId ? { turnId } : { queueEntryIds: ["queue_1"] }),
		});
		const at = session("active", ["queued first"]);
		const model = {
			...at,
			queue: { ...at.queue, clientMutationIds: ["foreign"] },
			pendingMutations: [
				accepted("z", "turn/steer", "turn_m7"),
				accepted("a", "turn/steer", "turn_m9"),
				accepted("foreign", "turn/queue"),
			],
		} as unknown as ThreadModel;
		const entries = reconcilePendingEntries("ref-1", [], model, new Map([["a", 1]]), () => true);
		expect(ghosts(model, entries, null, [], true).map((ghost) => ghost.key)).toEqual([
			"pending:z",
			"pending:a",
			"queue:queue_1",
		]);
	});

	it("orders steers, the queue, sends, then everything that needs a look", () => {
		const list = ghosts(
			session("active", ["queued"]),
			[
				pending({ id: "u", state: "blockedUnknown", text: "lost" }),
				pending({ id: "s", method: "steer", state: "accepted", text: "steer" }),
				pending({ id: "q", method: "queue", state: "submitting", text: "sending" }),
			],
			unsent("draft"),
			[row()],
			true,
		);
		expect(list.map((ghost) => ghost.state)).toEqual([
			"steering",
			"queued",
			"unconfirmed",
			"sending",
			"unconfirmed",
			"refused",
		]);
	});
});

it("shows what the phone knows before the session has loaded", () => {
	expect(ghosts(null, [], unsent("maybe sent"), [row()], true).map((ghost) => ghost.state)).toEqual([
		"unconfirmed",
		"refused",
	]);
});

describe("acting on the message you saw (Review Focus 2)", () => {
	const live = queue(["a", "b", "c"]);
	it("acts on the same entry when it is still in place", () => {
		expect(ghostActionTarget(live, { index: 1, id: "queue_2" })).toEqual({ index: 1, id: "queue_2" });
	});
	it("follows an entry that moved, and refuses one that left", () => {
		expect(ghostActionTarget(queue(["b", "c"], { ids: ["queue_2", "queue_3"] }), { index: 1, id: "queue_2" })).toEqual({
			index: 0,
			id: "queue_2",
		});
		expect(ghostActionTarget(live, { index: 0, id: "queue_9" })).toBeNull();
		expect(ghostActionTarget(null, { index: 0, id: "queue_1" })).toBeNull();
		expect(ghostActionTarget(live, { index: 0, id: "" })).toBeNull();
	});
});

it("shows at most three queued messages and counts the rest, never hiding the others", () => {
	const all = ghosts(session("active", ["1", "2", "3", "4", "5"]), [], unsent("draft"), [], true);
	const { shown, moreQueued } = shownGhosts(all);
	expect(shown.map((ghost) => ghost.text)).toEqual(["1", "2", "3", "draft"]);
	expect(moreQueued).toBe(2);
});

describe("what can act right now", () => {
	const list = () => ghosts(session("idle", ["queued"]), [], unsent("maybe sent"), [row()], true);

	it("leaves everything when the hub is there and the composer has loaded", () => {
		expect(whatCanActNow(list(), { connected: true, composerLoaded: true })).toEqual(list());
	});

	it("takes a queued message's actions away while the hub is away, and nothing else's", () => {
		const [queued, draft, refused] = whatCanActNow(list(), { connected: false, composerLoaded: true });
		expect(queued).toMatchObject({ text: "queued", buttons: [], menu: [] });
		expect(draft?.buttons).toEqual(["check", "discard"]);
		expect(refused?.buttons).toEqual(["edit", "discard"]);
	});

	it("hides a queued message's Edit until the composer can take it", () => {
		const [queued] = whatCanActNow(list(), { connected: true, composerLoaded: false });
		expect(queued).toMatchObject({ buttons: ["sendNow", "cancel"], menu: ["cancel"] });
	});

	it("omits Edit from a queued message carrying attached files while keeping steer and cancel", () => {
		const [queued] = ghosts(
			session("active", ["check this csv"], {
				queue: queue(["check this csv"], { imageCounts: [0], fileCounts: [1] }),
			}),
			[],
			null,
			[],
			true,
		);
		expect(queued).toMatchObject({ buttons: ["steerNow"], menu: ["cancel"] });
	});
});

describe("the phone's own outbox (phase 6)", () => {
	it("says a message will send when you're back online while offline", () => {
		const [ghost] = ghosts(session("idle"), [pending()], null, [], false);
		expect(ghost).toMatchObject({ state: "sending", buttons: [] });
		// Online, the same send says it is on its way instead.
		const online = ghosts(session("idle"), [pending()], null, [], true)[0];
		expect(online?.state).toBe("sending");
		expect(online?.caption).not.toBe(ghost?.caption);
		// The draft's ghost for a send the outbox still carries says the same.
		const carried = [pending({ text: "maybe sent" })];
		expect(ghosts(session("idle"), carried, unsent("maybe sent"), [], false)).toMatchObject([
			{ key: "draft:unconfirmed", state: "sending", caption: ghost?.caption },
		]);
	});

	it("says a message behind an unconfirmed one isn't on its way", () => {
		const lost = pending({ id: "lost", text: "lost", state: "blockedUnknown", createdAt: 1 });
		const next = pending({ id: "next", text: "next", createdAt: 2 });
		const caption = (entries: PendingTurnEntry[], id: string) =>
			ghosts(session("idle"), entries, null, [], true).find((ghost) => ghost.key === `pending:${id}`)?.caption;
		const onItsWay = caption([next], "next");
		expect(caption([lost, next], "next")).not.toBe(onItsWay);
		expect(caption([lost, next], "next")).not.toBe(caption([lost, next], "lost"));
		// One that went ahead of it, or that the hub already took, waits for nothing.
		expect(caption([pending({ id: "first", createdAt: 0 }), lost], "first")).toBe(onItsWay);
		expect(caption([lost, { ...next, state: "accepted" }], "next")).toBe(onItsWay);
		// The draft's ghost for a send the outbox still carries says the same.
		expect(ghosts(session("idle"), [lost, next], unsent("next"), [], true)).toMatchObject([
			{ key: "pending:lost" },
			{ key: "draft:unconfirmed", state: "sending", caption: caption([lost, next], "next") },
		]);
	});

	it("leaves out what another client has yet to hand over, and holds a message a Stop kept on the phone", () => {
		const list = ghosts(
			session("idle"),
			[pending({ id: "a", fromThisClient: false }), pending({ id: "b", state: "canceled", text: "held back" })],
			null,
			[],
			false,
		);
		expect(list).toEqual([
			{
				key: "pending:b",
				state: "held",
				text: "held back",
				caption: "Held · you stopped this turn",
				buttons: ["sendNow", "cancel"],
				menu: [],
				origin: { kind: "pending", clientMutationId: "b" },
			},
		]);
	});

	it("offers Check only while connected, and Discard on everything it couldn't confirm", () => {
		const lost = pending({ state: "blockedUnknown" });
		expect(ghosts(session("idle"), [lost], null, [], true)[0]?.buttons).toEqual(["check", "discard"]);
		expect(ghosts(session("idle"), [lost], null, [], false)[0]?.buttons).toEqual(["discard"]);
		expect(ghosts(session("idle"), [], unsent("maybe sent"), [], false)[0]?.buttons).toEqual(["discard"]);
	});

	it("never lets a message a Stop held stand in for an unconfirmed draft's send", () => {
		const list = ghosts(
			session("idle"),
			[pending({ id: "b", state: "canceled", text: "maybe sent" })],
			unsent("maybe sent"),
			[],
			true,
		);
		expect(list.map((ghost) => [ghost.key, ghost.state])).toEqual([
			["pending:b", "held"],
			["draft:unconfirmed", "unconfirmed"],
		]);
	});
});
