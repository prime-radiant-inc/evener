// ConversationService wraps an AppwireClient to provide a typed, capability-gated
// API for opening, reading, paging, and mutating a single session thread. It is
// the protocol/native service layer between the Zustand ConversationStore and
// the wire: the store calls the service; the service calls the client.
//
// The service does NOT create or own the socket — it wraps an existing
// AppwireClient (or any structurally compatible client, e.g. FakeClient in
// tests). It hydrates the wire Thread through the package (hydrateThread),
// projects the display rows via projectConversation, subscribes to
// notifications, and enforces ThreadCapabilities before every mutation: a
// false capability blocks the request entirely, never reaching the wire. A
// server-reported actionUnavailable triggers a non-subscribing capability
// re-read so the store's cached capabilities stay fresh.
//
// The service guards its current identity and capabilities with open epochs;
// the store owns profile/connection/conversation generations and view publication.

import type {
	AnyNotification,
	AppwireClient,
	AppwireClientLike,
	ForkParent,
	ThreadSubscriptionLease,
	InputItem,
	MethodName,
	MethodTypes,
	ModelListParams,
	ModelListResponse,
	MutationReceipt,
	SnapshotIdentity,
	Thread,
	ThreadCapabilities,
	ThreadClearResponse,
	ThreadForkResponse,
	ThreadHistoryItemsFetchResponse,
	ThreadItemPosition,
	ThreadReadResponse,
	ThreadTurnsListResponse,
	TranscriptDisplayConfigV1,
	TurnCancelQueuedResponse,
} from "@evener/appwire-client";
import {
	acquireThreadSubscription,
	hydrateThread,
	isOutlineUnsupportedError,
	isStaleCursorError,
	isThreadNotFound,
	mutationErrorData,
	RequestTimeoutError,
	supportsForkIdempotency,
	UnansweredForks,
} from "@evener/appwire-client";
import type { MobileConversation } from "../../projectedRows";
import { projectConversation } from "../../projectedRows";

// The bounded read page limit, centralized so every caller uses the same
// constant. The retained item cap lives with the shared projection helpers
// (the row module's RETAINED_ITEM_CAP, mobile-native/src/projectedRows.ts); nothing here needs its own
// copy.
export const READ_ITEM_LIMIT = 40;

// FORK_ENTRY_SOURCE_ITEM_KEY_TURN_ID fills the turn-id component of the item
// key forkFromTurn builds from transcriptEntryIndex. Mobile does not yet carry
// each transcript item's own key (MobileTimelineItem.transcriptKey) through
// to this call site, only its 1-based entry index; the hub's item-key parser
// (transcriptindex.ParseItemKey) recovers the divergence position from the
// key's ordinal alone and never reads this component, so a fixed placeholder
// is sufficient until that plumbing lands.
const FORK_ENTRY_SOURCE_ITEM_KEY_TURN_ID = "mobile-fork-entry";

// forkEntrySourceItemKey spells transcriptindex.ItemKey's format:
// apptranscript-item-v2:<turnID>:<entry ordinal>:<part>. transcriptEntryIndex
// is already 1-based (wire ThreadItem.transcriptEntryIndex, i.e. ordinal + 1),
// so the ordinal is transcriptEntryIndex - 1; part is 0 (the divergence names
// a transcript position, not a specific content part).
function forkEntrySourceItemKey(transcriptEntryIndex: number): string {
	return `apptranscript-item-v2:${FORK_ENTRY_SOURCE_ITEM_KEY_TURN_ID}:${transcriptEntryIndex - 1}:0`;
}

// The narrow client surface the service depends on. Structurally compatible
// with AppwireClient and FakeClient, so tests inject a FakeClient without
// pulling the real class's reconnect/heartbeat machinery.
export interface ConversationClientLike extends Pick<AppwireClientLike, "state" | "onReady" | "onStateChange"> {
	readonly initializeResult?: AppwireClientLike["initializeResult"];
	request<M extends MethodName>(
		method: M,
		params: MethodTypes[M]["params"],
		opts?: { timeoutMs?: number },
	): Promise<MethodTypes[M]["result"]>;
	onNotification(cb: (n: AnyNotification) => void): () => void;
	forceStop?(ref: string): Promise<void>;
	resumeThread?(ref: string): Promise<MethodTypes["thread/resume"]["result"]>;
}

// A function that generates a clientMutationId. Default uses crypto.randomUUID
// when available, falling back to a counter; tests inject a deterministic one.
export type IdFactory = () => string;

// The conversation's instanceId is the service's own fence value, not
// hydrateThread's pass-through of the wire field: a daemon-backed read always
// carries evener.instanceId (appsource/local_daemon.go stamps it with a
// thread-id fallback), but the hub's past-session read (app_threadread.go)
// stamps none, and the fork and queue affordances key on the field. One rule,
// applied here where the fence is computed, so the displayed conversation and
// the mutations it offers can never disagree about the instance.

export interface ConversationServiceOptions<ReadLease = unknown> {
	readonly idFactory?: IdFactory;
	// The clock hydrateThread stamps the model with; tests inject a fixed one.
	readonly now?: () => number;
	// The transcript display config the projection runs at (D24-5's content
	// dimension, routed through the seam): read at projection time, so a read
	// that starts under one level and lands after the user changed it projects
	// at the level the store will republish anyway. Null/undefined means the
	// show-everything default — a hub that does not support the settings, or a
	// host that has not supplied the resolver.
	readonly resolveDisplayConfig?: () => TranscriptDisplayConfigV1 | null;
	// Native wires these to its durable mutation host: onReadStart leases the
	// target just before the raw authoritative read, and onReadComplete hands
	// the same raw response back so the runtime can settle its dispatch gate
	// from exactly the snapshot that produces the conversation projection. A
	// host that has no runtime passes neither and nothing changes.
	readonly onReadStart?: (threadRef: string) => ReadLease | undefined;
	readonly onReadComplete?: (lease: ReadLease | undefined, response: ThreadReadResponse) => void | Promise<unknown>;
}

/** The most positions one request for rows may name. */
export const MAX_ROWS_AT = 64;

export interface ConversationReadProjection {
	conversation: MobileConversation;
	// The store applies out-of-window changes to the older pages it holds.
	changes?: ThreadReadResponse["changes"];
	// True when the read carried only changes for the held snapshot: the store
	// must merge it into the held history, never treat its (absent) window
	// turns as a replacement.
	deltaOnly?: boolean;
	olderCursor: string | null;
	hasEarlierItems?: boolean;
	hasLaterItems?: boolean;
	// True only on the stale-snapshot recovery path: the server refused the
	// held window as predating its bounded update log, and the fresh window
	// below replaces the held history instead of merging with it. A merge
	// would keep the older pages' stale content — an item that changed while
	// the client was disconnected — and advance the snapshot length past the
	// skipped update with no way back.
	replacedHeldHistory?: boolean;
}

// The canonical service interface — preserved for screen test mocks that only
// need the basic open/send/queue/interrupt/close surface.
export interface ConversationService {
	open(ref: string, cursor?: string): Promise<MobileConversation>;
	// The page above cursor, or above before (the oldest row kept after a trim):
	// with both, before rebases the cursor; with before alone the hub mints one.
	loadOlder(
		cursor: string | null,
		before?: ThreadItemPosition,
	): Promise<{
		// The page's own wire turns - the store
		// folds these into conversation.turns via the package's own
		// identity-aware merge (a turn can be split into fragments across the
		// page boundary; an id-only filter drops or double-counts the split),
		// so sessionTokens's turn-summed fallback covers what's actually loaded,
		// not just the first page, and projects the display rows from that
		// merged model (D23d: the model owns the older page and its cursor).
		turnsPage: ThreadTurnsListResponse;
		nextCursor?: string;
		hasEarlierItems?: boolean;
		hasLaterItems?: boolean;
	}>;
	/** The current rows at up to MAX_ROWS_AT positions of one record, or null when
	 * the hub or the session's daemon cannot name rows by position. */
	rowsAt(incarnation: string, positions: ThreadItemPosition[]): Promise<ThreadHistoryItemsFetchResponse | null>;
	subscribeNotifications(handler: (n: AnyNotification) => void): () => void;
	send(input: InputItem[]): Promise<MutationReceipt>;
	queue(input: InputItem[]): Promise<MutationReceipt>;
	interrupt(): Promise<MutationReceipt>;
	compact(): Promise<void>;
	shutdown(): Promise<void>;
	changeModel(modelProvider: string, model: string): Promise<void>;
	setVisionModel(visionModel: string): Promise<void>;
	setReasoningEffort(effort: string): Promise<void>;
	rename(name: string): Promise<void>;
	cancelQueued(index: number, expectedEntryId: string, expectedInstanceId: string): Promise<TurnCancelQueuedResponse>;
	close(): void;
}

export interface ConversationRecoveryActions {
	forceStop(): Promise<void>;
	resume(): Promise<void>;
	/** Whether the service has a thread open to address, so a stop or resume
	 * sent now reaches the hub instead of throwing before it. Only a read that
	 * succeeds installs the thread ref; a catch-up read of the same session
	 * leaves it in force, and opening a session withholds it until then. */
	canAddressThread(): boolean;
}

// Required live behavior interface for the live read/projection path. This
// must be implemented by any service that supports the live conversation
// features (readProjection, openProjected, rehydrate, coalescer, mutation
// state). It extends the canonical ConversationService with the live-only
// methods that must not be optional-fallback to the old open() path.
export interface LiveConversationService extends ConversationService {
	readProjection(ref: string, heldSnapshot?: SnapshotIdentity): Promise<ConversationReadProjection>;
}

/** A read of the session closed the binding this catalog read belongs to, or
 * has not opened one yet. It says nothing about the hub: the binding a later
 * read opens can ask again. */
export class ModelCatalogUnboundError extends Error {}

export interface ConversationModelCatalog {
	/** Rejects with ModelCatalogUnboundError when no one binding spans the read. */
	models(): Promise<ModelListResponse>;
}

export interface ConversationGoalActions {
	setGoal(objective: string): Promise<void>;
}

export interface ConversationForkActions {
	/** `parent` is what the client holds of the session, which tells a repeated
	 * request from one made after another message. */
	forkAside(parent: ForkParent | null): Promise<ThreadForkResponse>;
}

export interface ConversationTurnForkActions {
	/** Whether the hub answers a request repeated under its id with the fork it
	 * already made. */
	supportsForkIdempotency(): boolean;
	/** clientMutationId is the caller's saved id for this request; pass it only
	 * to a hub that supports it. */
	forkFromTurn(transcriptEntryIndex: number, clientMutationId?: string): Promise<ThreadForkResponse>;
}

export interface ConversationClearActions {
	clear(): Promise<ThreadClearResponse>;
	adoptClear(response: ThreadClearResponse): ConversationReadProjection;
}

// Asides whose answer never came. They outlive the service, which is replaced
// with every connection, and a lost connection is how an answer goes missing.
const unansweredAsides = new UnansweredForks();

let defaultIdCounter = 0;
function defaultIdFactory(): string {
	if (typeof crypto !== "undefined" && typeof crypto.randomUUID === "function") {
		return crypto.randomUUID();
	}
	defaultIdCounter += 1;
	return `cmid-${Date.now()}-${defaultIdCounter}`;
}

// The 12 legacy capability fields that must be present and boolean in every
// ThreadCapabilities. Extra keys from future protocol versions are allowed but
// never retained in the extracted copy; sharedNotes is one of those extras (see
// the absent-means-unsupported handling below).
const REQUIRED_CAPABILITY_FIELDS = [
	"send",
	"steer",
	"interrupt",
	"compact",
	"clear",
	"forkFromTurn",
	"shutdown",
	"changeModel",
	"changeVisionModel",
	"queue",
	"goal",
	"rename",
] as const;

// Extract and runtime-validate capabilities into a complete plain local
// ThreadCapabilities copy. All 12 required fields must be present and
// boolean; extra keys are allowed but not retained. Null, non-object,
// wrong-type, or throwing-getter inputs throw before any state write,
// leaving the ref+capabilities pair null/fail-closed. The returned copy
// never retains the response object or its getters.
function extractCapabilities(raw: unknown): ThreadCapabilities {
	if (raw === null || typeof raw !== "object") {
		throw new Error("ConversationService: capabilities is not an object");
	}
	const obj = raw as Record<string, unknown>;
	const caps: ThreadCapabilities = {
		send: false,
		steer: false,
		interrupt: false,
		compact: false,
		clear: false,
		forkFromTurn: false,
		shutdown: false,
		changeModel: false,
		changeVisionModel: false,
		sharedNotes: false,
		queue: false,
		goal: false,
		rename: false,
	};
	for (const field of REQUIRED_CAPABILITY_FIELDS) {
		const value = obj[field];
		if (typeof value !== "boolean") {
			throw new Error(`ConversationService: capability "${field}" is not a boolean`);
		}
		caps[field] = value;
	}
	// sharedNotes is newer than the protocol version this client still speaks, so
	// a peer built before it omits the field entirely: absent means "not
	// supported" and must not reject the whole payload, which would fail every
	// capability-gated action for the session. A present value is still validated.
	const sharedNotes = obj.sharedNotes;
	if (sharedNotes !== undefined) {
		if (typeof sharedNotes !== "boolean") {
			throw new Error(`ConversationService: capability "sharedNotes" is not a boolean`);
		}
		caps.sharedNotes = sharedNotes;
	}
	// The hub stamps pageBefore on reads and on the status frames it relays; a
	// hub that predates it omits it, which leaves it absent (no paging before).
	const pageBefore = obj.pageBefore;
	if (pageBefore !== undefined) {
		if (typeof pageBefore !== "boolean") {
			throw new Error(`ConversationService: capability "pageBefore" is not a boolean`);
		}
		caps.pageBefore = pageBefore;
	}
	// voiceArm is the hub's per-session answer, stamped on reads and on the status
	// frames it relays. A hub that predates it omits the field; dropping a pushed
	// value would replace a read's true with the default and hide voice.
	const voiceArm = obj.voiceArm;
	if (voiceArm !== undefined) {
		if (typeof voiceArm !== "boolean") {
			throw new Error(`ConversationService: capability "voiceArm" is not a boolean`);
		}
		caps.voiceArm = voiceArm;
	}
	return caps;
}

type MutationKind = "send" | "queue" | "cancel" | "interrupt" | "clear";
export const CANONICAL_MUTATION_DISPOSITIONS = ["applied", "replayed"] as const;
export type CanonicalMutationDisposition = (typeof CANONICAL_MUTATION_DISPOSITIONS)[number];

const CANONICAL_MUTATION_PROJECTION: Readonly<Record<MutationKind, "pending" | "reflected" | "removed">> = {
	send: "pending",
	queue: "pending",
	cancel: "removed",
	interrupt: "reflected",
	clear: "reflected",
};

/** Whether a refused read says that no later one can serve the session: it was
 * deleted, or the hub finds neither a daemon nor saved history for it. */
export function sessionIsGone(error: unknown): boolean {
	return mutationErrorData(error)?.mutationOutcome === "targetDeleted" || isThreadNotFound(error);
}

/** An action the service refused by itself, before anything left the phone. */
export class ActionNotSentError extends Error {}

function requireObject(raw: unknown, label: string): Record<string, unknown> {
	if (raw === null || typeof raw !== "object" || Array.isArray(raw)) {
		throw new Error(`ConversationService: ${label} is not an object`);
	}
	return raw as Record<string, unknown>;
}

function exactObject(raw: unknown, keys: readonly string[], label: string): Record<string, unknown> {
	const object = requireObject(raw, label);
	const actual = Object.keys(object).sort();
	const expected = [...keys].sort();
	if (actual.length !== expected.length || actual.some((key, index) => key !== expected[index])) {
		throw new Error(`ConversationService: ${label} has unexpected keys`);
	}
	return object;
}

function nonemptyString(raw: unknown, label: string): string {
	if (typeof raw !== "string" || raw.trim() === "") {
		throw new Error(`ConversationService: ${label} is empty or invalid`);
	}
	return raw;
}

// Every receipt carries the correlation fields below, and each mutation kind
// adds the keys its own receipt requires. A key from KNOWN_RECEIPT_KEYS that a
// kind does not expect is a malformed receipt and is rejected; a key outside
// that vocabulary is an additive field no shipped build has seen, and is
// ignored. Jesse's 2026-09-17 ruling keeps additive AppWire changes on the
// current ProtocolVersion, so an older peer must read a new optional key as no
// information -- rejecting it would turn every additive wire field into a hard
// failure for a phone build already in testers' hands (issue #1759). The
// vocabulary is derived from the per-kind tables below so the two cannot drift.
// The result envelope around a receipt stays exact via exactObject.
const RECEIPT_CORRELATION_KEYS = ["clientMutationId", "disposition", "threadId", "projectionState"] as const;

type RequiredReceiptKey = (typeof RECEIPT_CORRELATION_KEYS)[number] | "turnId" | "queueEntryIds";

const REQUIRED_RECEIPT_KEYS_BY_KIND: Readonly<Record<MutationKind, readonly RequiredReceiptKey[]>> = {
	send: [...RECEIPT_CORRELATION_KEYS, "turnId"],
	interrupt: [...RECEIPT_CORRELATION_KEYS, "turnId"],
	queue: [...RECEIPT_CORRELATION_KEYS, "queueEntryIds"],
	cancel: [...RECEIPT_CORRELATION_KEYS, "queueEntryIds"],
	clear: [...RECEIPT_CORRELATION_KEYS],
};

// A receipt key the daemon includes only when it has something to report: any
// kind may name the instance the receipt is bound to.
const OPTIONAL_RECEIPT_KEYS_ANY_KIND = ["instanceId"] as const;

const KNOWN_RECEIPT_KEYS: ReadonlySet<string> = new Set([
	...Object.values(REQUIRED_RECEIPT_KEYS_BY_KIND).flat(),
	...OPTIONAL_RECEIPT_KEYS_ANY_KIND,
]);

function decodedReceipt(raw: unknown, expectedKeys: readonly string[], label: string): Record<string, unknown> {
	const receipt = requireObject(raw, label);
	const expected = new Set(expectedKeys);
	for (const key of Object.keys(receipt)) {
		if (!expected.has(key) && KNOWN_RECEIPT_KEYS.has(key)) {
			throw new Error(`ConversationService: ${label} has unexpected keys`);
		}
	}
	for (const key of expected) {
		if (!Object.hasOwn(receipt, key)) {
			throw new Error(`ConversationService: ${label} is missing ${key}`);
		}
	}
	return receipt;
}

function decodeMutationResult(
	kind: MutationKind,
	raw: unknown,
	clientMutationId: string,
	expectedInstanceId: string,
): MutationReceipt {
	const resultKeys =
		kind === "clear"
			? ["receipt", "thread", "ref"]
			: kind === "send"
				? ["receipt", "turn"]
				: kind === "cancel"
					? [
							"receipt",
							"removedText",
							...(raw !== null && typeof raw === "object" && "removedImages" in raw ? ["removedImages"] : []),
						]
					: ["receipt"];
	const result = exactObject(raw, resultKeys, `${kind} result`);
	if (kind === "cancel") {
		if (
			typeof result.removedText !== "string" ||
			("removedImages" in result &&
				(!Number.isSafeInteger(result.removedImages) || (result.removedImages as number) < 0))
		) {
			throw new Error("ConversationService: invalid cancellation echo");
		}
	}
	if (kind === "send") {
		const turn = result.turn;
		if (turn === null || typeof turn !== "object" || Array.isArray(turn)) {
			throw new Error("ConversationService: send result turn is not an object");
		}
		nonemptyString((turn as Record<string, unknown>).id, "send turn id");
	}

	const receiptObject =
		result.receipt !== null && typeof result.receipt === "object" ? (result.receipt as Record<string, unknown>) : null;
	const kindReceiptKeys = REQUIRED_RECEIPT_KEYS_BY_KIND[kind];
	const requiredReceiptKeys: string[] = [...kindReceiptKeys];
	for (const key of OPTIONAL_RECEIPT_KEYS_ANY_KIND) {
		if (receiptObject !== null && Object.hasOwn(receiptObject, key)) {
			requiredReceiptKeys.push(key);
		}
	}
	const receipt = decodedReceipt(result.receipt, requiredReceiptKeys, `${kind} receipt`);
	if (receipt.clientMutationId !== clientMutationId) {
		throw new Error(`ConversationService: ${kind} receipt correlation mismatch`);
	}
	if (!CANONICAL_MUTATION_DISPOSITIONS.includes(receipt.disposition as CanonicalMutationDisposition)) {
		throw new Error(`ConversationService: ${kind} receipt was not applied`);
	}
	const disposition = receipt.disposition as CanonicalMutationDisposition;
	if (receipt.projectionState !== CANONICAL_MUTATION_PROJECTION[kind]) {
		throw new Error(`ConversationService: ${kind} projection state is invalid`);
	}
	const decoded: MutationReceipt = {
		clientMutationId,
		disposition,
		threadId: nonemptyString(receipt.threadId, `${kind} thread id`),
		projectionState: nonemptyString(receipt.projectionState, `${kind} projection state`),
	};
	if (Object.hasOwn(receipt, "instanceId")) {
		if (receipt.instanceId !== expectedInstanceId) {
			throw new Error(`ConversationService: ${kind} receipt instance mismatch`);
		}
		decoded.instanceId = expectedInstanceId;
	}
	// decodedReceipt has checked the kind's keys are present and no other
	// known key is, so the kind's table says which of these the receipt holds.
	if (kindReceiptKeys.includes("turnId")) {
		decoded.turnId = nonemptyString(receipt.turnId, `${kind} turn id`);
	}
	if (kindReceiptKeys.includes("queueEntryIds")) {
		const ids = receipt.queueEntryIds;
		if (!Array.isArray(ids) || ids.length === 0 || ids.some((id) => typeof id !== "string" || id.trim() === "")) {
			throw new Error("ConversationService: queue entry ids are empty or invalid");
		}
		decoded.queueEntryIds = [...ids];
	}
	return decoded;
}

function validateCancelQueued(
	result: unknown,
	clientMutationId: string,
	expectedInstanceId: string,
	expectedThreadId: string,
	expectedEntryId: string,
): void {
	const receipt = decodeMutationResult("cancel", result, clientMutationId, expectedInstanceId);
	const ids = receipt.queueEntryIds;
	if (
		receipt.threadId !== expectedThreadId ||
		receipt.instanceId !== expectedInstanceId ||
		ids?.length !== 1 ||
		ids[0] !== expectedEntryId
	) {
		throw new Error("ConversationService: queue action receipt identity mismatch");
	}
}

export function createConversationService<ReadLease = unknown>(
	client: ConversationClientLike | AppwireClient,
	options: ConversationServiceOptions<ReadLease> = {},
): LiveConversationService &
	ConversationModelCatalog &
	ConversationGoalActions &
	ConversationForkActions &
	ConversationTurnForkActions &
	ConversationClearActions &
	ConversationRecoveryActions {
	const idFactory: IdFactory = options.idFactory ?? defaultIdFactory;
	const now = options.now ?? Date.now;
	// The display config this read's projection runs at, read at projection
	// time (see the option's own comment). A null/undefined answer keeps the
	// show-everything default.
	const displayConfig = (): TranscriptDisplayConfigV1 | undefined => options.resolveDisplayConfig?.() ?? undefined;

	// Current thread identity and capabilities, set by open() / readProjection().
	// Mutations check these before reaching the wire; a re-read on
	// actionUnavailable refreshes them. ref+capabilities form one lifecycle
	// pair, installed together only on the current epoch's success. Opening a
	// session clears BOTH before awaiting, so a mutation cannot send against a
	// prior thread's gates or the pending thread's not-yet-validated ref, and a
	// failed open leaves both null: requireRef-only operations
	// (setReasoningEffort, cancelQueued, loadOlder) also fail before any wire
	// call. A catch-up read of the session already open keeps the pair, with the
	// capabilities pushed since, until its answer replaces it.
	let ref: string | null = null;
	let subscription: { ref: string; lease: ThreadSubscriptionLease } | null = null;
	const subscribedRead = (threadRef: string) => {
		if (subscription?.ref !== threadRef) {
			subscription?.lease.release();
			subscription = { ref: threadRef, lease: acquireThreadSubscription(client, threadRef) };
		}
		return subscription.lease;
	};
	let modelScope: ModelListParams | null = null;
	// Retain the instance shown by the full read; a capability-only refresh
	// must not redirect a draft to a replacement session.
	let instanceId: string | null = null;
	let threadId: string | null = null;
	let opening: {
		ref: string;
		threadId: string | null;
		pushed: { threadId: string; caps: ThreadCapabilities } | null;
	} | null = null;
	let capabilities: ThreadCapabilities | null = null;
	// A frame named another thread under the open ref: a Clear elsewhere put a
	// new session there. Most actions carry the ref alone, so one sent now could
	// land in a session the person has not seen; the read this owes withholds the
	// address until it answers.
	let replacedElsewhere = false;
	let notificationUnsub: (() => void) | null = null;
	type PendingProjection = {
		ref: string;
		instanceId: string | null;
		// Paging waits on the whole projected publish, not the raw RPC: the
		// response alone is not the state a page's cursor must be seated against.
		// The publish spans the raw response, the projection work and commit, and
		// the host's read fence, so paging that waited on the raw read could seat a
		// cursor against a projection the publish had not installed yet.
		publish: Promise<ConversationReadProjection>;
	};
	let pendingProjection: PendingProjection | null = null;

	// Monotonic service/open epoch. Every open/readProjection/close increments
	// it; an in-flight read captures its epoch and only installs ref+caps if
	// its epoch is still current when it resolves. This makes stale
	// completions (an older open resolving after a newer open, or a refresh
	// resolving after close/reopen) no-ops against the live pair.
	let openEpoch = 0;

	function requireQueueInstance(expected: string): string {
		const threadRef = requireRef();
		if (nonemptyString(expected, "observed thread instance id") !== instanceId)
			throw new Error("The session instance changed. Try again.");
		return threadRef;
	}

	function forgetThread(): void {
		ref = null;
		modelScope = null;
		instanceId = null;
		threadId = null;
		capabilities = null;
	}

	function beginOpen(threadRef: string, catchUp = false): number {
		opening = {
			ref: threadRef,
			threadId: ref === threadRef ? threadId : null,
			pushed: null,
		};
		// Starting a read invalidates the prior epoch, so a stale answer installs
		// nothing. Unless it catches up on the session already open, it also
		// clears ref and capabilities before the await: no mutation or
		// requireRef-only operation (setReasoningEffort, cancelQueued, loadOlder)
		// can reach the wire until the pair is installed together on success. The
		// requested threadRef is captured only in the epoch; it is NOT written to
		// ref until success.
		openEpoch += 1;
		if (!catchUp || ref !== threadRef || replacedElsewhere) forgetThread();
		replacedElsewhere = false;
		return openEpoch;
	}

	function readWithPushedCapabilities(thread: Thread, epoch: number): Thread {
		extractCapabilities(thread.evener.capabilities);
		const pushed = opening?.pushed;
		if (openEpoch !== epoch || pushed?.threadId !== thread.id) return thread;
		return {
			...thread,
			evener: { ...thread.evener, capabilities: pushed.caps },
		};
	}

	function requireRef(): string {
		if (ref === null) throw new ActionNotSentError("ConversationService: no thread open");
		return ref;
	}

	function requireCap(cap: keyof ThreadCapabilities, action: string): void {
		if (capabilities === null || !capabilities[cap]) {
			throw new ActionNotSentError(`Action "${action}" is not available for this thread`);
		}
	}

	// Hand the same raw authoritative read back to the host's fence. A fence
	// failure is non-fatal to the conversation read: the read itself succeeded,
	// and a fence that cannot settle leaves the runtime's durable dispatch gate
	// blocked (the fail-safe direction) until a later read reconciles it. The
	// host that owns the gate asks for that read. The failure must never turn a
	// good projection into a conversation error.
	async function reconcileRead(lease: ReadLease | undefined, response: ThreadReadResponse): Promise<void> {
		if (options.onReadComplete === undefined) return;
		try {
			await options.onReadComplete(lease, response);
		} catch (error) {
			console.error("ConversationService: read fence failed", error);
		}
	}

	return {
		async open(threadRef, _cursor) {
			pendingProjection = null;
			// The compatibility cursor is intentionally ignored: open() must send
			// exactly the canonical unbounded subscribed open request. Bounded
			// live projection lives exclusively in readProjection; cursor paging
			// lives exclusively in thread/turns/list. An open clears BOTH ref and
			// capabilities before the await so the service is fail-closed during
			// the read; the pair is installed together only on success.
			const epoch = beginOpen(threadRef);
			const readLease = options.onReadStart?.(threadRef);
			const response: ThreadReadResponse = await subscribedRead(threadRef).read({ includeTurns: true });
			// Compute ALL response-derived projection work BEFORE committing the
			// pair — a throw here leaves ref+capabilities null/fail-closed. Only
			// commit the pair after projection succeeds and the epoch is still
			// current; a stale successful result returns without committing.
			const thread = readWithPushedCapabilities(response.thread, epoch);
			const readInstanceId = nonemptyString(
				response.thread.evener.instanceId ?? response.thread.id,
				"thread instance id",
			);
			const conversation = projectConversation(
				{
					...hydrateThread({ ...response, thread }, threadRef, now()),
					instanceId: readInstanceId,
				},
				undefined,
				displayConfig(),
			);
			const caps = extractCapabilities(thread.evener.capabilities);
			const readModelScope = { harness: thread.source, cwd: thread.cwd };
			if (openEpoch === epoch) {
				modelScope = readModelScope;
				instanceId = readInstanceId;
				threadId = response.thread.id;
				ref = threadRef;
				capabilities = caps;
				opening = null;
			}
			// Reconcile the host's durable dispatch gate only for a read whose
			// projection actually installed: a failed projection or a stale epoch
			// leaves the gate blocked.
			if (openEpoch === epoch) await reconcileRead(readLease, response);
			return conversation;
		},

		async readProjection(threadRef, heldSnapshot) {
			const pagingInstance =
				ref === threadRef ? instanceId : pendingProjection?.ref === threadRef ? pendingProjection.instanceId : null;
			const epoch = beginOpen(threadRef, true);
			const readLease = options.onReadStart?.(threadRef);
			const readOnce = (snapshot?: SnapshotIdentity) =>
				subscribedRead(threadRef).read({
					includeTurns: true,
					itemsView: "fragment",
					itemLimit: READ_ITEM_LIMIT,
					...(snapshot ? { heldSnapshot: snapshot } : {}),
				});
			// The publish is the whole projected read: the raw response, the
			// projection work and pair commit, and then the host's read fence. Paging
			// waits on it (see PendingProjection), so a page can never be seated
			// against a projection the publish has not installed.
			const publish = (async (): Promise<ConversationReadProjection> => {
				let response: ThreadReadResponse;
				let replacedHeldHistory = false;
				try {
					try {
						response = await readOnce(heldSnapshot);
					} catch (error) {
						// A held snapshot that predates the server's bounded update log
						// is refused with transcriptItemCursorStale. The refusal
						// indicts the held window, not the thread: without a
						// fallback, every refresh and reconnect re-derives the same
						// stale window from the retained history and fails the same
						// way, so the conversation cannot recover. Retry exactly once
						// with no held snapshot: the fresh window replaces the held
						// history through this same publish, and the draft lives in
						// the store, untouched here.
						if (heldSnapshot === undefined || !isStaleCursorError(error)) throw error;
						response = await readOnce(undefined);
						replacedHeldHistory = true;
					}
				} catch (error) {
					if (openEpoch === epoch) {
						if (sessionIsGone(error)) forgetThread();
						// The address that stands no longer waits on this read.
						if (ref !== null) opening = null;
					}
					throw error;
				}
				// From here the answer decides, not what was known before it: one
				// that cannot be taken in leaves the service fail-closed.
				if (openEpoch === epoch) forgetThread();
				// Compute ALL response-derived projection work BEFORE committing the
				// pair — a throw in hydration or projectConversation (or a
				// malformed response) leaves ref+capabilities null/fail-closed. Only
				// commit the pair after all projection succeeds and the epoch is still
				// current; a stale successful result returns without committing.
				const thread = readWithPushedCapabilities(response.thread, epoch);
				const readInstanceId = nonemptyString(
					response.thread.evener.instanceId ?? response.thread.id,
					"thread instance id",
				);
				const conversation = projectConversation(
					{
						...hydrateThread({ ...response, thread }, threadRef, now()),
						instanceId: readInstanceId,
					},
					undefined,
					displayConfig(),
				);
				const olderCursor = response.olderCursor ?? null;
				const caps = extractCapabilities(thread.evener.capabilities);
				const readModelScope = { harness: thread.source, cwd: thread.cwd };
				if (openEpoch === epoch) {
					modelScope = readModelScope;
					instanceId = readInstanceId;
					threadId = response.thread.id;
					ref = threadRef;
					capabilities = caps;
					opening = null;
				}
				// Reconcile the host's durable dispatch gate only after the projection
				// installed, so a failed projection or a stale epoch leaves it blocked.
				if (openEpoch === epoch) await reconcileRead(readLease, response);
				return {
					conversation,
					changes: response.changes,
					...(response.deltaOnly === true ? { deltaOnly: true } : {}),
					olderCursor,
					...(replacedHeldHistory ? { replacedHeldHistory: true } : {}),
					hasEarlierItems: thread.turns?.some((turn) => turn.hasEarlierItems === true) ?? false,
					hasLaterItems: thread.turns?.some((turn) => turn.hasLaterItems === true) ?? false,
				};
			})();
			pendingProjection = { ref: threadRef, instanceId: pagingInstance, publish };
			return publish;
		},

		async loadOlder(cursor, before) {
			const pending = pendingProjection;
			if ((ref === null || opening !== null) && pending !== null && pending.instanceId !== null) {
				// A page is seated against the projection a refresh is about to
				// install. Paging waits for it while retaining its cursor.
				const expected = pending;
				let projection: PendingProjection = pending;
				for (;;) {
					// Wait for the projected publish, not the raw RPC: the host's read
					// fence and the pair commit both sit inside it, so a page is seated
					// only after the state it pages against is installed. A rejection
					// here is the read's own failure, surfaced unchanged.
					await projection.publish;
					if (pendingProjection === projection) break;
					const next: PendingProjection | null = pendingProjection;
					if (next === null || next.ref !== expected.ref || next.instanceId !== expected.instanceId) {
						throw new Error("ConversationService: thread changed while paging");
					}
					projection = next;
				}
				if (ref !== expected.ref || instanceId !== expected.instanceId) {
					throw new Error("ConversationService: thread changed while paging");
				}
			}
			const threadRef = requireRef();
			let response: ThreadTurnsListResponse;
			try {
				response = await client.request("thread/turns/list", {
					ref: threadRef,
					...(cursor !== null ? { cursor } : {}),
					...(before !== undefined ? { before } : {}),
					itemsView: "fragment",
					itemLimit: READ_ITEM_LIMIT,
				});
			} catch (error) {
				if (!isStaleCursorError(error)) throw error;
				// The store owns the single authoritative refresh so the refreshed
				// cursor and visible projection are published together.
				throw error;
			}
			return {
				turnsPage: response,
				nextCursor: response.nextCursor,
				hasEarlierItems: response.data.some((turn) => turn.hasEarlierItems === true),
				hasLaterItems: response.data.some((turn) => turn.hasLaterItems === true),
			};
		},

		async rowsAt(incarnation, positions) {
			const threadRef = requireRef();
			if (client.initializeResult?.features?.historyOutlineV1 !== true) return null;
			try {
				return await client.request("evener/thread/history/items/fetch", { ref: threadRef, incarnation, positions });
			} catch (error) {
				if (isOutlineUnsupportedError(error)) return null;
				throw error;
			}
		},

		subscribeNotifications(handler) {
			if (notificationUnsub !== null) {
				notificationUnsub();
			}
			const unsubscribe = client.onNotification((notification) => {
				const target = notification.params as { ref?: string; threadId?: string };
				if (ref !== null && target.ref === ref && target.threadId && target.threadId !== threadId) {
					if (opening === null) replacedElsewhere = true;
					else {
						forgetThread();
						opening.threadId = null;
					}
				}
				if (notification.method === "thread/status/changed") {
					const params = notification.params;
					const committed = ref !== null && params.ref === ref && params.threadId === threadId;
					const pending =
						opening !== null &&
						params.ref === opening.ref &&
						(opening.threadId === null || params.threadId === opening.threadId);
					if ((committed || pending) && params.capabilities !== undefined) {
						// A push during a read is newer than its answer, which must not undo it.
						try {
							const next = extractCapabilities(params.capabilities);
							if (committed) capabilities = next;
							if (pending && opening) opening.pushed = { threadId: params.threadId, caps: next };
						} catch {
							return;
						}
					}
				}
				handler(notification);
			});
			notificationUnsub = unsubscribe;
			return () => {
				if (notificationUnsub === unsubscribe) {
					unsubscribe();
					notificationUnsub = null;
				}
			};
		},

		async send(input) {
			requireCap("send", "send");
			const threadRef = requireRef();
			const expectedInstanceId = nonemptyString(instanceId, "thread instance id");
			const clientMutationId = idFactory();
			const result = await client.request("turn/start", {
				ref: threadRef,
				clientMutationId,
				expectedInstanceId,
				input,
			});
			return decodeMutationResult("send", result, clientMutationId, expectedInstanceId);
		},

		async queue(input) {
			requireCap("queue", "queue");
			const threadRef = requireRef();
			const expectedInstanceId = nonemptyString(instanceId, "thread instance id");
			const clientMutationId = idFactory();
			const result = await client.request("turn/queue", {
				ref: threadRef,
				clientMutationId,
				expectedInstanceId,
				input,
			});
			return decodeMutationResult("queue", result, clientMutationId, expectedInstanceId);
		},

		async interrupt() {
			requireCap("interrupt", "interrupt");
			const threadRef = requireRef();
			const expectedInstanceId = nonemptyString(instanceId, "thread instance id");
			const clientMutationId = idFactory();
			const result = await client.request("turn/interrupt", {
				ref: threadRef,
				clientMutationId,
				expectedInstanceId,
			});
			return decodeMutationResult("interrupt", result, clientMutationId, expectedInstanceId);
		},

		async compact() {
			requireCap("compact", "compact");
			const threadRef = requireRef();
			try {
				await client.request("thread/compact/start", { ref: threadRef });
			} catch (error) {
				// The answer comes when the compaction ends, however long that
				// takes. The thread's status shows it running and over.
				if (!(error instanceof RequestTimeoutError)) throw error;
			}
		},

		async clear() {
			requireCap("clear", "clear");
			const targetRef = requireRef();
			const expectedInstanceId = nonemptyString(instanceId, "thread instance id");
			const clientMutationId = idFactory();
			const response = await client.request("thread/clear", {
				ref: targetRef,
				expectedInstanceId,
				clientMutationId,
			});
			const replacementInstance = nonemptyString(response.thread?.evener?.instanceId, "replacement instance id");
			const receipt = decodeMutationResult("clear", response, clientMutationId, replacementInstance);
			if (
				response.ref !== targetRef ||
				response.thread.evener.ref !== targetRef ||
				receipt.threadId !== response.thread.id ||
				receipt.instanceId !== replacementInstance
			)
				throw new Error("The clear response does not match the replacement session.");
			return response;
		},

		adoptClear(response) {
			if ((ref ?? opening?.ref) !== response.ref)
				throw new Error("The conversation changed before the clear could be displayed.");
			const thread = response.thread;
			beginOpen(response.ref);
			const replacementInstance = nonemptyString(thread.evener.instanceId, "replacement instance id");
			const conversation = projectConversation(
				{
					...hydrateThread({ thread }, response.ref, now()),
					instanceId: replacementInstance,
				},
				undefined,
				displayConfig(),
			);
			const caps = extractCapabilities(thread.evener.capabilities);
			modelScope = { harness: thread.source, cwd: thread.cwd };
			instanceId = replacementInstance;
			threadId = thread.id;
			ref = response.ref;
			capabilities = caps;
			opening = null;
			return { conversation, olderCursor: null };
		},

		supportsForkIdempotency() {
			return supportsForkIdempotency(client);
		},

		async forkFromTurn(transcriptEntryIndex, clientMutationId) {
			if (!Number.isSafeInteger(transcriptEntryIndex) || transcriptEntryIndex <= 0)
				throw new Error("The selected message has no persisted fork position.");
			requireCap("forkFromTurn", "forkFromTurn");
			const parentRef = requireRef();
			const response = await client.request("thread/fork", {
				ref: parentRef,
				sourceItemKey: forkEntrySourceItemKey(transcriptEntryIndex),
				deferInput: true,
				...(clientMutationId === undefined ? {} : { clientMutationId }),
			});
			const childRef = nonemptyString(response.thread?.evener?.ref, "fork session reference");
			if (childRef === parentRef) throw new Error("The fork response did not identify a new session.");
			return response;
		},

		async forkAside(parent) {
			requireCap("forkFromTurn", "forkAside");
			const parentRef = requireRef();
			const response = await unansweredAsides.send(client, { ref: parentRef, aside: true }, parent, idFactory);
			const childRef = nonemptyString(response.thread?.evener?.ref, "aside session reference");
			if (childRef === parentRef) throw new Error("The aside response did not identify a new session.");
			return response;
		},

		async shutdown() {
			requireCap("shutdown", "shutdown");
			const threadRef = requireRef();
			await client.request("thread/shutdown", { ref: threadRef });
		},

		async forceStop() {
			const threadRef = requireRef();
			if (typeof client.forceStop !== "function") {
				throw new Error("ConversationService: force stop is unavailable");
			}
			await client.forceStop(threadRef);
		},

		async resume() {
			const threadRef = requireRef();
			if (typeof client.resumeThread !== "function") {
				throw new Error("ConversationService: resume is unavailable");
			}
			await client.resumeThread(threadRef);
		},

		canAddressThread() {
			return ref !== null;
		},

		async models() {
			if (ref === null || !modelScope) throw new ModelCatalogUnboundError("No model catalog scope is available.");
			const epoch = openEpoch;
			const scope = modelScope;
			const catalog = await client.request("model/list", { ...scope });
			// A catch-up read that was already out can move the session elsewhere.
			if (epoch !== openEpoch || modelScope?.harness !== scope.harness || modelScope?.cwd !== scope.cwd)
				throw new ModelCatalogUnboundError("The conversation changed while loading models.");
			return catalog;
		},

		async changeModel(modelProvider, model) {
			requireCap("changeModel", "changeModel");
			const threadRef = requireRef();
			await client.request("thread/model/set", {
				ref: threadRef,
				modelProvider,
				model,
			});
		},

		async setVisionModel(visionModel) {
			requireCap("changeVisionModel", "setVisionModel");
			const threadRef = requireRef();
			await client.request("thread/vision-model/set", {
				ref: threadRef,
				visionModel,
			});
		},

		async setReasoningEffort(effort) {
			const threadRef = requireRef();
			await client.request("thread/reasoning-effort/set", {
				ref: threadRef,
				reasoningEffort: effort,
			});
		},

		async setGoal(objective) {
			requireCap("goal", "setGoal");
			const threadRef = requireRef();
			const result = await client.request("goal/set", { ref: threadRef, objective });
			const response = exactObject(result, ["started"], "goal result");
			if (typeof response.started !== "boolean") {
				throw new Error("ConversationService: invalid goal acknowledgment");
			}
		},

		async rename(name) {
			requireCap("rename", "rename");
			const threadRef = requireRef();
			await client.request("evener/thread/name/set", { ref: threadRef, name });
		},

		async cancelQueued(index, expectedEntryId, expectedInstanceId) {
			const threadRef = requireQueueInstance(expectedInstanceId);
			const expectedThreadId = nonemptyString(threadId, "thread id");
			const clientMutationId = idFactory();
			const result = await client.request("turn/cancelQueued", {
				ref: threadRef,
				index,
				clientMutationId,
				expectedEntryId,
				expectedInstanceId,
			});
			validateCancelQueued(result, clientMutationId, expectedInstanceId, expectedThreadId, expectedEntryId);
			return result;
		},

		close() {
			subscription?.lease.release();
			subscription = null;
			pendingProjection = null;
			if (notificationUnsub !== null) {
				notificationUnsub();
				notificationUnsub = null;
			}
			// Increment the epoch and clear the pair so a refresh that was in
			// flight before close cannot republish into the closed service.
			openEpoch += 1;
			opening = null;
			forgetThread();
		},
	};
}
