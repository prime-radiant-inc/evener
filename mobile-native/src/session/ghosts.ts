// The dashed ghost bubbles at the transcript's end, just above the composer
// (spec 8.5 and 14):
// - steers on their way to the agent's next step;
// - your queued messages, in the order they will send;
// - your messages a Stop held before they left the phone;
// - your messages not yet reflected;
// - anything the phone couldn't confirm, or the hub refused.
import {
	hasForeignHarness,
	isQueueParked,
	isTurnActive,
	runsWithoutDaemon,
	SHUT_DOWN_STATUSES,
	sessionControls,
	type ThreadModel,
} from "@evener/appwire-client";
import {
	canEditQueuedMessage,
	canRemoveQueuedMessage,
	type MutationOutboxRecord,
	normalizeText,
	type PendingTurnEntry,
	pendingEntryPreview,
	queueEntryAt,
	transcriptMutationIds,
} from "@evener/appwire-client/state/mutation";
import type { NativeMutationRecoveryRow } from "../MutationRecoveryPanel";

export type GhostState = "steering" | "queued" | "held" | "ended" | "sending" | "unconfirmed" | "parked" | "refused";

export type GhostAction = "steerNow" | "sendNow" | "edit" | "cancel" | "check" | "discard";

export interface QueueEntryRef {
	index: number;
	id: string;
}

export type RecoveryGhostRow = Pick<
	NativeMutationRecoveryRow,
	"clientMutationId" | "status" | "reason" | "text" | "actions"
> &
	Partial<
		Pick<NativeMutationRecoveryRow, "carriesAttachments" | "queuedText" | "promotedEntryId" | "stop" | "unconfirmed">
	>;

export type GhostOrigin =
	| { kind: "queue"; entry: QueueEntryRef }
	| { kind: "pending"; clientMutationId: string }
	// A draft that stands in for a matched outbox row carries that row's id, so
	// its Discard can clear both (the draft's uncertainty and the row).
	| { kind: "draft"; clientMutationId?: string }
	| { kind: "parked"; parkId: string }
	| { kind: "recovery"; row: RecoveryGhostRow };

export interface Ghost {
	key: string;
	state: GhostState;
	text: string;
	caption: string;
	/** The text buttons on the bubble itself. */
	buttons: GhostAction[];
	/** What tapping the bubble offers. */
	menu: GhostAction[];
	/** Why an action you'd expect isn't offered. */
	note?: string;
	origin: GhostOrigin;
	/** Durable proof of a locally waiting message, not a daemon queue entry. */
	localQueued?: boolean;
	/** A local pending identity replacing the matched unconfirmed draft ghost
	 * keeps that draft's existing attachment presentation. */
	showDraftAttachments?: boolean;
}

export type GhostSource = Pick<
	ThreadModel,
	"status" | "capabilities" | "queue" | "turns" | "harness" | "servingFacts" | "waitingInputUnknown"
>;

export interface LocalQueuedEditReadiness {
	/** The current DraftDocument snapshot, or null when unavailable. */
	document: { loaded: boolean; submitting: boolean; error: string | null } | null;
	/** imageSelection.getSnapshot().busy, including pending encoding. */
	encodingAttachments: boolean;
}

/** Supplied from the current screen's identity and scoped durable snapshot.
 * Pending entries alone never prove that a message has not been attempted. */
export interface LocalQueuedMessages {
	targetRef: string;
	threadId: string;
	instanceId: string;
	records: readonly MutationOutboxRecord[];
	readiness: LocalQueuedEditReadiness;
}

/** Local Edit appends beside current work. It never uses the empty-composer
 * guard for rejected recovery. Both renderers consume this projected policy. */
function localQueuedEditReady({ document, encodingAttachments }: LocalQueuedEditReadiness): boolean {
	return !!document && document.loaded && !document.submitting && document.error === null && !encodingAttachments;
}

/** A send the draft holds as uncertain: its text as you wrote it, and as it
 * went out, with image markers translated the way the outbox records it. */
export interface UnconfirmedSend {
	text: string;
	sentText: string;
}

/** One composition a deliberate replacement set aside. */
export interface ParkedDraft extends UnconfirmedSend {
	id: string;
}

const CAPTIONS: Record<GhostState, string> = {
	steering: "Steering · arrives at the next step",
	queued: "Queued · sends when this turn ends",
	held: "Held · you stopped this turn",
	ended: "Did not run",
	sending: "Sending…",
	unconfirmed: "Couldn't confirm this was sent",
	parked: "Replaced by your new draft",
	refused: "Couldn't send this",
};

/** A queued message with no turn running to wait for: the session rests or has
 * shut down. The hub doesn't say whether a Stop left it there. */
const SENDS_NEXT_TURN = "Queued · sends with the next turn";
/** A steer with no turn to join, as after a Stop parked it. */
const STEERS_NEXT_TURN = "Steering · sends with the next turn";

const STEER_REFUSED = "Couldn't steer with this";
/** Why a message for a deleted session comes back; the hub sends no words. */
const SESSION_GONE = "the session is gone";
const STOP_REFUSED = "Couldn't stop this turn";
const QUEUE_CHANGED = "The queue has changed since, so this can't be sent as it was.";

/** A message the phone holds until it can send it (ruling 14): nothing is
 * sending while the connection is down. */
const WAITING_TO_SEND = "Will send when you're back online";

/** The outbox sends in order and stops at a message it can't confirm, so
 * nothing behind one is sending until you check or discard it. */
const WAITING_BEHIND_UNCONFIRMED = "Will send once you check or discard the unconfirmed message";

const STEERS = new Set(["steer", "drain", "promote"]);
/** The states of an input the daemon has, whichever client sent it. */
const HELD_BY_SESSION = new Set(["accepted", "claimed", "held", "ended"]);

/** `session` is null until the session first loads: the phone's own
 * unconfirmed send and refused messages still show. `connected` is whether
 * the hub is reachable now: Check needs it, Discard never does (spec
 * principle 2: a control shows only when it can act), and a message this
 * phone still holds says it waits for the connection. */
export function ghosts(
	session: GhostSource | null,
	pending: readonly PendingTurnEntry[] | null | undefined,
	unconfirmedDraft: UnconfirmedSend | null,
	recovery: readonly RecoveryGhostRow[],
	connected: boolean,
	local?: LocalQueuedMessages,
	parkedDrafts?: readonly ParkedDraft[],
): Ghost[] {
	// Every client shows the inputs the session holds, whoever sent them. What
	// another client has not handed over yet is its own to show.
	const waiting = (pending ?? []).filter((entry) => entry.fromThisClient || HELD_BY_SESSION.has(entry.state));
	const localRecord = (entry: PendingTurnEntry) =>
		local?.records.find(
			(record) =>
				record.clientMutationId === entry.id &&
				record.state === entry.state &&
				record.targetRef === local.targetRef &&
				record.threadId === local.threadId &&
				(record.instanceId ?? record.threadId) === local.instanceId,
		);
	const confirmButtons: GhostAction[] = connected ? ["check", "discard"] : ["discard"];
	const unconfirmedHead = waiting.findIndex((entry) => entry.state === "blockedUnknown");
	const sendingCaption = (entry: PendingTurnEntry): string => {
		// The session has another client's input, whatever this phone's
		// connection does.
		if (!entry.fromThisClient) return CAPTIONS.sending;
		if (!connected) return WAITING_TO_SEND;
		const behind = unconfirmedHead !== -1 && waiting.indexOf(entry) > unconfirmedHead;
		return behind && entry.state === "submitting" ? WAITING_BEHIND_UNCONFIRMED : CAPTIONS.sending;
	};
	const steering = (entry: PendingTurnEntry) => STEERS.has(entry.method) && HELD_BY_SESSION.has(entry.state);
	// A steer joins the turn that runs; with none, the next one takes it.
	const steeringCaption =
		session !== null && !isTurnActive(session.status.type)
			? STEERS_NEXT_TURN
			: session !== null && hasForeignHarness(session)
				? "Steering · sends when this turn ends"
				: CAPTIONS.steering;
	const out: Ghost[] = waiting
		.filter(steering)
		.map((entry) => pendingGhost(entry, "steering", [], entry.state === "held" ? STEERS_NEXT_TURN : steeringCaption));
	// A queued message this phone is steering with shows once, as its steer:
	// a promote names its message, and a drain takes the queue at the revision
	// it names (anything queued after that is still queued).
	const promoted = new Set(waiting.flatMap((entry) => entry.queueEntryId ?? []));
	const draining = waiting.some((entry) => drainsShownQueue(session, entry));
	if (session && !draining)
		out.push(
			...queueGhosts(session).filter(
				(ghost) => !(ghost.origin.kind === "queue" && promoted.has(ghost.origin.entry.id)),
			),
		);
	// The draft keeps a send uncertain until the store confirms it, and the
	// outbox admits the same send first, so a binding change in between or a
	// crash leaves both holding it. One ghost shows: the outbox knows how far
	// the send got, and the draft keeps what you can do about it. The draft's
	// uncertainty is about its latest send, and the store orders pending rows
	// by when they were admitted (reconcilePendingEntries), so the last match
	// is the one: an earlier send of the same words keeps its own ghost.
	const sameSend =
		unconfirmedDraft === null
			? undefined
			: waiting.findLast(
					(entry) =>
						(entry.method === "send" || entry.method === "queue") &&
						// A message a Stop held never left the phone: it shows as its
						// own held ghost, never as the draft's send in flight.
						entry.state !== "canceled" &&
						normalizeText(entry.text) === normalizeText(unconfirmedDraft.sentText),
				);
	const sameRecord = sameSend && localRecord(sameSend);
	// An uncertain send keeps its draft capture: the draft ghost's Discard also
	// dismisses that capture, and the pending ghost's does not.
	const locallyWaitingDraft =
		sameRecord !== undefined && canRemoveQueuedMessage(sameRecord) && sameSend?.state !== "blockedUnknown";
	for (const entry of waiting) {
		if (steering(entry) || (entry === sameSend && !locallyWaitingDraft)) continue;
		const record = localRecord(entry);
		// An uncertain row carries its own Check/Discard pair; the queue's own
		// Edit/Cancel menu would be a second control set on one ghost.
		const removable = record !== undefined && canRemoveQueuedMessage(record) && entry.state !== "blockedUnknown";
		const editable =
			record !== undefined && canEditQueuedMessage(record) && !!local && localQueuedEditReady(local.readiness);
		const first = out.length;
		// A message a Stop held before it left the phone comes back as held,
		// with Send now and Cancel, like the queue of a session at rest (spec 8.5).
		if (entry.state === "canceled") {
			// A held drain sends only the queue it saw; once that has changed the
			// hub would refuse it, and the queue shows its messages again.
			const stale = session !== null && entry.queueRevision !== undefined && !drainsShownQueue(session, entry);
			out.push(
				stale
					? { ...pendingGhost(entry, "held", ["cancel"]), note: QUEUE_CHANGED }
					: pendingGhost(entry, "held", ["sendNow", "cancel"]),
			);
		} else if (entry.state === "blockedUnknown") out.push(pendingGhost(entry, "unconfirmed", confirmButtons));
		else if (entry.state === "held") out.push(pendingGhost(entry, "queued", [], SENDS_NEXT_TURN));
		// Its turn ended before the conversation held it: it never sends, and
		// the session records it as it is.
		else if (entry.state === "ended") out.push(pendingGhost(entry, "ended", []));
		else out.push(pendingGhost(entry, "sending", [], sendingCaption(entry)));
		if (removable) {
			const ghost = out[first];
			ghost.localQueued = true;
			ghost.menu = editable ? ["edit", "cancel"] : ["cancel"];
			if (entry === sameSend) ghost.showDraftAttachments = true;
		}
	}
	if (unconfirmedDraft !== null && !locallyWaitingDraft) {
		// While the outbox still carries the send, nothing is yours to do yet,
		// as with any send in flight.
		const sending = sameSend !== undefined && sameSend.state !== "blockedUnknown";
		const state: GhostState = sending ? "sending" : "unconfirmed";
		out.push({
			key: "draft:unconfirmed",
			state,
			text: unconfirmedDraft.text,
			caption: sending ? sendingCaption(sameSend) : CAPTIONS[state],
			buttons: sending ? [] : confirmButtons,
			menu: sending ? [] : ["edit"],
			// The outbox row this ghost stands in for, when there is one: Discard
			// must clear both, or the row returns as its own ghost.
			origin: sameSend === undefined ? { kind: "draft" } : { kind: "draft", clientMutationId: sameSend.id },
		});
	}
	for (const parked of parkedDrafts ?? []) {
		out.push({
			key: `draft:parked:${parked.id}`,
			state: "parked",
			text: parked.text,
			caption: CAPTIONS.parked,
			buttons: ["discard"],
			menu: ["edit"],
			origin: { kind: "parked", parkId: parked.id },
		});
	}
	// A refused promotion took nothing while its message still waits in the
	// queue, so the queue alone shows that message. The row comes back if the
	// message leaves the queue and nothing has settled the promotion.
	const waitingEntries = new Set(connected ? currentQueueIds(session) : []);
	for (const row of recovery) {
		if (row.promotedEntryId !== undefined && waitingEntries.has(row.promotedEntryId)) continue;
		out.push(recoveryGhost(row, confirmButtons));
	}
	return out;
}

/** The places in the daemon's queue of the messages to show as waiting. The
 * daemon's history can name a message before its queue lets go of it, and then
 * the transcript alone shows it. An entry without a submission id stays. */
export function waitingQueueIndexes({ queue, turns }: Pick<ThreadModel, "queue" | "turns">): number[] {
	const all = Array.from({ length: queue?.depth ?? 0 }, (_, index) => index);
	const ids = queue?.clientMutationIds;
	if (!ids?.length) return all;
	const recorded = transcriptMutationIds(undefined, turns);
	return all.filter((index) => !recorded.has(ids[index] ?? ""));
}

/** What a queued message says: its full text, else its preview, else "". */
export function queuedMessageText(queue: GhostSource["queue"], index: number): string {
	return queue?.texts?.[index] || queue?.preview?.[index] || "";
}

/** The entries the authority over the queue lists: a running daemon, or the
 * session's journal while no daemon runs it. Every other queue can be out of
 * date: history that stands in for a failed read, an answer of unknown origin,
 * a daemon's answer once its session has shut down, and a queue held over from
 * before because the journal could not be read. */
function currentQueueIds(session: GhostSource | null): readonly string[] {
	if (session === null || session.waitingInputUnknown) return [];
	const { status, servingFacts } = session;
	const fromDaemon = servingFacts?.servedFrom === "live-daemon" && !SHUT_DOWN_STATUSES.has(status.type);
	return fromDaemon || runsWithoutDaemon(status, servingFacts) ? (session.queue?.ids ?? []) : [];
}

function drainsShownQueue(session: GhostSource | null, entry: PendingTurnEntry): boolean {
	return entry.queueRevision !== undefined && entry.queueRevision === session?.queue?.revision;
}

/** Whether this phone has a steer of its own, on its way or held, with the
 * queue as shown: a promote of a message still in it, or a drain of it. Steer
 * all now would take those messages too, so it waits. */
export function steeringWithQueue(
	session: GhostSource | null,
	pending: readonly PendingTurnEntry[] | null | undefined,
): boolean {
	const ids = session?.queue?.ids ?? [];
	return (pending ?? []).some(
		(entry) =>
			entry.fromThisClient &&
			((entry.queueEntryId !== undefined && ids.includes(entry.queueEntryId)) || drainsShownQueue(session, entry)),
	);
}

function queueGhosts(session: GhostSource): Ghost[] {
	const queue = session.queue;
	const depth = queue?.depth ?? 0;
	const resting = isQueueParked(session.status.type, depth);
	// Changing the queue of a stopped session takes the runtime it lost.
	const stopped = SHUT_DOWN_STATUSES.has(session.status.type);
	const canDrain = sessionControls(session.status.type, session.capabilities, depth).drain;
	return waitingQueueIndexes(session).map((index): Ghost => {
		const id = queue?.ids?.[index];
		const fullText = queue?.texts?.[index] ?? "";
		const text = queuedMessageText(queue, index) || "Queued message";
		const buttons: GhostAction[] = resting
			? canDrain
				? ["sendNow", "cancel"]
				: ["cancel"]
			: canDrain
				? ["steerNow"]
				: [];
		// Edit restores text only, so any attachment-bearing or textless row omits it.
		const entry = queue ? queueEntryAt(queue, index) : undefined;
		const carriesAttachments = (entry?.imageCount ?? 0) > 0 || (entry?.fileCount ?? 0) > 0;
		const menu: GhostAction[] = fullText.trim() && !carriesAttachments ? ["edit", "cancel"] : ["cancel"];
		return {
			key: `queue:${id ?? `index-${index}`}`,
			state: "queued",
			text,
			caption: stopped || resting ? SENDS_NEXT_TURN : CAPTIONS.queued,
			buttons: id && !stopped ? buttons : [],
			menu: id && !stopped ? menu : [],
			origin: { kind: "queue", entry: { index, id: id ?? "" } },
		};
	});
}

function pendingGhost(
	entry: PendingTurnEntry,
	state: GhostState,
	buttons: GhostAction[],
	caption = CAPTIONS[state],
): Ghost {
	return {
		key: `pending:${entry.id}`,
		state,
		text: pendingEntryPreview(entry) || "Message",
		caption,
		buttons,
		menu: [],
		origin: { kind: "pending", clientMutationId: entry.id },
	};
}

function recoveryGhost(row: RecoveryGhostRow, confirmButtons: GhostAction[]): Ghost {
	const gone = row.status === "orphaned";
	const refused = gone || (row.status === "rejected" && !row.unconfirmed);
	const canEdit = row.actions.includes("restore");
	const buttons: GhostAction[] = refused ? (canEdit ? ["edit", "discard"] : ["discard"]) : confirmButtons;
	let refusal = row.queuedText === undefined ? CAPTIONS.refused : STEER_REFUSED;
	if (row.stop) refusal = STOP_REFUSED;
	const reason = gone ? SESSION_GONE : row.reason;
	return {
		key: `recovery:${row.clientMutationId}`,
		state: refused ? "refused" : "unconfirmed",
		text: row.queuedText || row.text || (row.stop ? "Stop" : "Message"),
		caption: refused ? (reason ? `${refusal} · ${reason}` : refusal) : CAPTIONS.unconfirmed,
		buttons,
		menu: !refused && canEdit ? ["edit"] : [],
		// Edit brings back text only, so a refused message with an image offers
		// just Discard, and says why.
		...(refused && !canEdit && row.carriesAttachments
			? { note: "This message carried an image, so it can't be restored to the draft here." }
			: {}),
		origin: { kind: "recovery", row },
	};
}

/** The ghosts with only the actions that can act right now. A queued
 * message's actions go to the hub, so none show while it's away; the message
 * still does. Its Edit writes into the composer, so it waits for the composer
 * to load. Everything else acts on this phone. */
export function whatCanActNow(
	all: readonly Ghost[],
	{ connected, composerLoaded }: { connected: boolean; composerLoaded: boolean },
): Ghost[] {
	return all.map((ghost) => {
		if (ghost.origin.kind !== "queue") return ghost;
		if (!connected) return { ...ghost, buttons: [], menu: [] };
		if (composerLoaded) return ghost;
		const available = (action: GhostAction) => action !== "edit";
		return { ...ghost, buttons: ghost.buttons.filter(available), menu: ghost.menu.filter(available) };
	});
}

/** The queue entry a ghost's button acts on, re-checked against the live queue
 * at the press: the same message at its current place, or null once it has
 * left the queue. A press never acts on whatever now sits at the index the
 * ghost rendered with (Review Focus 2). */
export function ghostActionTarget(queue: ThreadModel["queue"], entry: QueueEntryRef): QueueEntryRef | null {
	if (!entry.id) return null;
	const ids = queue?.ids ?? [];
	if (ids[entry.index] === entry.id) return entry;
	const index = ids.indexOf(entry.id);
	return index === -1 ? null : { index, id: entry.id };
}

/** At most three queued messages show at the transcript's end (ruling 18); the
 * rest are counted, and open the Queue sheet. Every other ghost shows. */
export const SHOWN_QUEUED = 3;

/** The QueueSheet host and transcript overflow must use the same membership,
 * including local waiting/held rows, never uncertain or refused recovery. */
export function isQueuedGhost(ghost: Ghost): boolean {
	return ghost.origin.kind === "queue" || ghost.localQueued === true;
}

export function shownGhosts(all: readonly Ghost[]): { shown: Ghost[]; moreQueued: number } {
	let queued = 0;
	const shown: Ghost[] = [];
	for (const ghost of all) {
		if (isQueuedGhost(ghost)) {
			queued += 1;
			if (queued > SHOWN_QUEUED) continue;
		}
		shown.push(ghost);
	}
	return { shown, moreQueued: Math.max(0, queued - SHOWN_QUEUED) };
}
