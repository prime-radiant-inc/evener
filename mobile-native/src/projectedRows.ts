// The canonical row module between the shared transcript projector and the
// phone's timeline.
//
// The package's projectThread (@evener/appwire-client) classifies a thread's
// turns into ProjectedEntry kinds (item | thinking | intent | critical); this
// module maps each kind onto the native MobileTimelineItem union the phone
// renders, and folds a whole ThreadModel's turns into the row list the store
// publishes. It is the D24 end state: the pre-shared-projector private family
// (mobile/src/conversation/, deleted in D24-6) is gone, the row vocabulary and
// the timeline projection are re-homed here, and every consumer — the store's
// seam (mobile-native/src/conversation/state/conversation.ts), the service (mobile-native/src/conversation/services/
// conversation.ts) and the ~14 native screens — imports them from this file.
//
// The projection takes the user's transcript display config (D24-5's content
// dimension, routed through the locked seam): which items exist as rows at
// all is the shared projector's decision at that config, so the projection
// runs once, at the user's level, inside the store's display boundary. A
// config-less call keeps the show-everything default (PROJECT_EVERYTHING
// below), exactly what the seam projected before the routing landed.
//
// The operator's summary-only ruling (Sep-25): a summarized tool-action row —
// the projector's "intent" entry — carries ONLY its summary line at compact
// levels (chat/intent); its full detail (arguments, output, error, exit
// code, duration, call id) returns at tools/activity/full, where the
// projector routes the same call through its "item" entry. The row is marked
// summaryOnly so the presentation layer renders the line without an
// expansion affordance. Its two clock times stay as metadata, so the run it
// folds into can say how long it took (Jesse, 2026-09-27).
//
// Two robustness behaviors are canonical here (D24-3 deferred them to the
// re-home): a blank/whitespace tool label falls back to "Tool" instead of "",
// and a duration whose timestamps do not parse is dropped instead of NaN.
// The forward-compatibility rules are load-bearing exactly as before: an
// unknown ItemModel.type never disappears; it becomes a neutral collapsed
// activity row. Every string on a row is untrusted plain text.

import {
	ACTION_SUMMARY_UNAVAILABLE,
	type AskQuestionRef,
	attentionWarningNotice,
	codeCallEvidence,
	configFingerprint,
	APPROVAL_DECISION_EVENT_KIND,
	ERROR_EVENT_KIND,
	echoesTurnError,
	hasItemFailure,
	isActiveItem,
	isInformationalWarning,
	isNonZeroExit,
	isSuppressedSteeringKind,
	jobWatchEvidence,
	joinedReasoningParagraphs,
	joinWarningParts,
	liveAskQuestions,
	makeTranscriptDisplayConfig,
	MEMORY_CONTEXT_EVENT_KIND,
	isParentSteer,
	MEMORY_CONTEXT_LABEL,
	type MemoryContextObservation,
	parseMemoryContext,
	parseAskUserQuestions,
	parseTaskListData,
	pendingTextJoined,
	isQuietYield,
	PROMPT_EVENT_KINDS,
	projectThread,
	steeringLabel,
	steeringNotificationFragments,
	stripSystemReminder,
	systemEventWords,
	composeStepWords,
	delegateSendEarlierResponses,
	delegateSendResponse,
	delegateSendWaitIgnoredReason,
	toolFamily,
	toolExitCode,
	toolStepWords,
	housekeepingAction,
	agentNoteBody,
	statedIntentOf,
	warningWords,
} from "@evener/appwire-client";
import type {
	AgentNoteBody,
	CodeCallEvidence,
	DelegateSendEarlierResponse,
	ItemImage,
	ItemModel,
	ProjectedEntry,
	SteeringFragment,
	StepWords,
	TaskRow,
	ThreadModel,
	TranscriptDisplayConfigV1,
	Turn,
	TurnModel,
} from "@evener/appwire-client";
import { hubTime } from "@evener/appwire-client/state/navigation";

// --- the conversation native holds -------------------------------------------

// The package ThreadModel, as reducer.hydrateThread produces it, plus the
// display rows this module projects from its turns.
export type MobileConversation = ThreadModel & {
	items: MobileTimelineItem[];
};

// --- display rows -------------------------------------------------------------
// Every field is untrusted plain text; only assistant Markdown is sanitized
// later (markdown.ts). Treat string fields as display-only, never executable.

// One image attachment row entry: the package's ItemImage (src is the resolved
// fetch URL, name the wire's own field carried alongside) keyed for display.
export type AttachmentRef = ItemImage & { id: string };

// Lifecycle state of a collapsed activity row (tool call, reasoning, or an
// unknown forward-compatible item). "running" while in progress, "completed"
// on clean settlement, "failed" when the wire carried an error (status stays
// "completed" even for errored calls — error presence is the real signal).
export type ActivityState = "running" | "completed" | "failed";

// Durable activity family discriminator, independent of the display `label`.
// The projection sets this from the item's *type* — commandExecution (tool)
// vs reasoning vs anything else — never from the label string, so a
// commandExecution whose toolName is "Reasoning" is still family "tool" and a
// reasoning item is family "reasoning". Closed type: tool | reasoning | unknown.
// Consumers branch on `family`, never on `label`, so a renamed or localized
// label cannot change an item's family.
export type ActivityFamily = "tool" | "reasoning" | "unknown";

// Expandable detail behind a one-line activity card. Every field is plain
// text — never raw HTML — and may be truncated by the renderer. `arguments`
// is the tool's argumentsJSON verbatim (untrusted JSON text), `output` is the
// tool result text, `error` is the tool-result error text. `callId` lets a
// diagnostics disclosure cite the stable identifier without exposing it in
// the default collapsed row.
export interface ActivityDetail {
	description?: string;
	// A tool step's words when it has no intent of its own ("Read agent/tree.go
	// · lines 1-40"): the package's toolStepSummary, the web's words, read once
	// here from the whole step, since a summary-only row keeps no output.
	summary?: string;
	// The same words in parts (the package's toolStepWords), so a step line
	// can set what the step acted on in Menlo.
	words?: StepWords;
	arguments?: string;
	output?: string;
	error?: string;
	exitCode?: number;
	// What a housekeeping call did, in a run's words (the package's
	// housekeepingAction, read here from the whole item): "cleared its note"
	// against "updated its note". A run's line reads it rather than re-deriving
	// the same decision from the fields below, so a step and its run never
	// disagree. Absent for every other tool, and for a summary-only row, which
	// no longer carries what the decision reads.
	action?: string;
	durationMs?: number;
	callId?: string;
	// The item's startedAt/completedAt parsed to epoch milliseconds, the same
	// way durationMs is: absent when either timestamp is missing or fails to
	// parse.
	startedAtMs?: number;
	endedAtMs?: number;
	// A task_list step's task list as the call returned it (the item's raw
	// state), read once here like summary. Absent for every other tool, and
	// for a call from a daemon that didn't return one.
	tasks?: readonly DetailTask[];
	// What a notes_agent_set step's body shows, decided once here from the
	// whole item (the package's agentNoteBody, which the web's body reads too):
	// the note the call left, as written; the call's intent when the row's line
	// does not already say it; the arguments neither consumes; the call's own
	// arguments when the body would otherwise show nothing; and the
	// confirmation its body paints only when the note itself is not shown. A
	// result-only row still shows what the note now says, since the stored note
	// rides the result, and paints no intent or leftovers, since its arguments
	// were not retained. Absent for every other tool.
	agentNote?: AgentNoteBody;
	// What a job_watch step shows when opened, in words (the package's
	// jobWatchEvidence): "" when its line says it all. Absent for every other
	// step, and for a watch result this build can't read.
	watchEvidence?: string;
	// A message to a subagent's reply and the reason its wait was ignored,
	// read once here from the item's raw state or, failing that, what the tool
	// printed (the package's delegateSendResponse and
	// delegateSendWaitIgnoredReason, which the web's body reads too). Absent
	// for every other step, and when the send got no reply or its wait was
	// honoured.
	sendReply?: string;
	// The earlier results a send's wait carried ahead of its own reply, oldest
	// first (the package's delegateSendEarlierResponses): results the caller
	// had not yet received, each in words with its status. Absent when there
	// are none.
	sendEarlierReplies?: readonly DelegateSendEarlierResponse[];
	sendWaitIgnored?: string;
	// A run_code cell's decoded nested-call evidence (the package's
	// codeCallEvidence), read once here from the item's raw state. Absent for
	// every other step and for a call from a daemon that didn't record one.
	codeCall?: CodeCallEvidence;
}

// A task as a step's detail carries it: only what the checklist draws. The
// rest of a task (its prompt, notes and times) would ride every retained
// task_list row, past the bound on what a row may cost.
export type DetailTask = Pick<TaskRow, "id" | "status" | "description">;

export interface ActivityMember {
	id: string;
	label: string;
	family: ActivityFamily;
	state: ActivityState;
	detail: ActivityDetail;
	// Carried from the member's own row when the cluster absorbed a
	// summary-only (intent) row, so the presentation layer renders the
	// expanded member the same way it renders the cluster.
	summaryOnly?: boolean;
	transcriptKey?: string;
	position?: { entry: number; item: number };
	turnId?: string;
}

// Tone of a steering/lifecycle notice row. "info" for every daemon steer
// (a loop-detected or provider-failure steer included: the failure it answers
// shows as the turn's own error), "warning" for the WARNING_EVENT_KINDS system
// events, "attention" for a daemon warning a human should see
// (attentionWarningNotice: amber, spec 8.2's Warning), and "system" for every
// other system event.
export type NoticeTone = "info" | "warning" | "attention" | "system";

export type NoticeOrigin = "steering" | "system";

export type NoticeFamily =
	| "informational"
	| "warning"
	| "hidden-instruction"
	| "system-prelude"
	| "lifecycle"
	| "diagnostic"
	// A human's Allow or Deny on a sandbox escalation (Approval history).
	| "approval"
	| "unknown-system";

// The mobile timeline item union. A pure projection of one thread's turns
// into the families the phone timeline renders. Discriminated by `kind`.
export type MobileTimelineItem =
	// origin is set only when this row projects a user-sourced steering item
	// (the message was steered into the transcript mid-turn); a userMessage
	// row never carries it.
	(
		| {
				kind: "user";
				id: string;
				text: string;
				transcriptEntryIndex?: number;
				origin?: "steered";
				actor?: ItemModel["actor"];
		  }
		// A shared-notes update, steered in by the app itself (spec 8.8). Kept
		// apart from "user" rows so it never renders as a message bubble.
		| { kind: "note"; id: string; text: string }
		// roundKey: the key a reply keeps from its first streamed frame through
		// its recording (see withRowKey), where it has one.
		// callKey: the same, for a communicate reply, which is keyed by its
		// call instead of its round (a round can hold both a stream and a
		// communicate, and the communicate's message is recorded under the
		// call, not the round).
		| {
				kind: "assistant";
				id: string;
				markdown: string;
				streaming: boolean;
				roundKey?: string;
				callKey?: string;
		  }
		| {
				kind: "activity";
				id: string;
				label: string;
				// Durable activity-family discriminator, independent of `label`. The
				// projection sets this from the item's type (commandExecution → "tool",
				// reasoning → "reasoning", anything else → "unknown"), never from the
				// label text. Required: every activity constructor MUST set it to a
				// concrete ActivityFamily; consumers branch on `family`, never `label`.
				family: ActivityFamily;
				state: ActivityState;
				detail: ActivityDetail;
				// The operator's summary-only ruling: the row shows ONLY its
				// summary line (detail.description) — nothing to expand. Set on the
				// projector's intent entries; the presentation layer renders the line
				// without an expansion affordance.
				summaryOnly?: boolean;
				members?: ActivityMember[];
		  }
		| {
				kind: "notice";
				id: string;
				origin: NoticeOrigin;
				steeringKind?: string;
				// A steering notice from the session's parent agent: a message in
				// the conversation, not daemon steering.
				fromParent?: true;
				eventKind?: string;
				exitCode?: number;
				family: NoticeFamily;
				tone: NoticeTone;
				text: string;
				// Shown in place of the text, with a chevron, until opened: a
				// daemon steer's kind, or a compaction's summary.
				label?: string;
				// The text is markdown, and opens rendered as markdown.
				rendersMarkdown?: boolean;
				// A quiet yield's demoted companion prose, riding flat beneath its
				// note rather than folded behind it.
				commentary?: string;
				// The decoded automatic memory refresh, present only when the
				// recorded raw.memoryContext validates. Absent means the payload
				// could not be decoded, so an opened refresh falls back to its
				// complete original text. `text` carries that recorded message, decoded
				// or not, but the row is a display-bounded copy: an opened refresh
				// reads the complete original from the retained canonical model
				// (TimelineItem's sourceTurns), so the literal Source is independent
				// of the decoded content.
				memoryContext?: MemoryContextObservation;
				// A steer that delivers <delegate-notification> or
				// <job-notification> blocks, parsed: the transcript reads it as
				// the notifications it carries (spec 8.2, 9), never as the markup.
				notifications?: SteeringFragment[];
				// A daemon warning's what-to-do, read as a quiet second line.
				hint?: string;
				// When an approval decision was made (epoch ms), for its "5m ago".
				decidedAtMs?: number;
		  }
		// The pending ask_user questions of one call, each carrying that call's id
		// (AskQuestionRef.callId); the composer renders them as interactive cards
		// with a single "Send answers" action.
		| { kind: "question"; id: string; questions: AskQuestionRef[] }
		// thought: a thought the projector didn't show (its redacted critical
		// reasoning), which the transcript reads as one quiet line.
		// attention: a warning, drawn amber (spec 8.2's Warning), not a failure's red.
		| { kind: "failure"; id: string; title: string; detail: string; thought?: boolean; attention?: boolean }
		| { kind: "attachments"; id: string; items: AttachmentRef[] }
	) & {
		transcriptKey?: string;
		sourceTranscriptKey?: string;
		position?: { entry: number; item: number };
		// The turn this row's item belongs to (ItemModel.turnId), or the failing
		// turn's id on a turn-error failure row (failureItem). Absent when the
		// source carried none.
		turnId?: string;
	};

// --- the entry mapping --------------------------------------------------------

// What a row needs beyond the entry itself. The projector's ProjectedEntry
// carries its source item, but not the two things the projection reads from
// the wider model while building the same rows:
//   - turnStatus: an item with no status of its own is live exactly while its
//     turn is (isActiveItem), so a running/completed activity depends on it;
//   - asks: only an ask_user call that is still answerable becomes a question
//     row (liveAsksFor). An absent map means "nothing answerable", which keeps
//     this function pure and gives every call site the same behavior.
export interface ProjectedRowContext {
	readonly turnStatus?: string;
	readonly asks?: ReadonlyMap<string, AskQuestionRef[]>;
	// The session's directory, which a shell step's leading "cd <cwd> && "
	// only repeats (toolStepSummary strips it).
	readonly cwd?: string;
}

// One ProjectedEntry becomes one row (or none, for a warning with nothing to
// show). Attachments emitted alongside a source row are the timeline fold's
// concern (itemAttachments below), not this mapping's — the row kinds here
// are the four the projector emits.
export function projectedRow(entry: ProjectedEntry, context: ProjectedRowContext = {}): MobileTimelineItem | null {
	switch (entry.kind) {
		case "item":
			return rowForItem(entry.item, context);
		case "intent":
			// An intent is the projector's summarized tool action: per the
			// operator's summary-only ruling the row carries ONLY its summary
			// line, and the projector's own `failed` classification is honored
			// here rather than re-derived.
			return intentRow(entry, context);
		case "thinking":
			// A compact trace row (see reasoningPlaceholderRow): the live
			// current thought stays a content-free placeholder; a settled
			// thought carries its text as the row's expandable detail. The
			// projector's own live rule rides on the entry, so the phone and
			// the web cannot drift.
			return {
				...reasoningPlaceholderRow(entry.item, entry.live),
				...itemIdentity(entry.item),
			};
		case "critical":
			if (entry.item.type === "reasoning") return criticalReasoningRow(entry);
			return rowForItem(entry.item, context);
		default:
			return unhandledEntryKind(entry);
	}
}

// Unreachable while ProjectedEntry's union is the four kinds above: a fifth
// kind fails to compile here (never), while returning null keeps the runtime
// contract (MobileTimelineItem | null, never undefined).
function unhandledEntryKind(_entry: never): null {
	return null;
}

// The operator's summary-only ruling: at compact levels (the projector's
// intent entries) a SETTLED tool action carries ONLY its summary line. The
// projector hands its trimmed rationale; the source item's full detail
// (arguments, output, exit code, duration) is dropped — it returns at
// tools/activity/full, where the same call is an "item" entry. The
// "unavailable" placeholder means the source carried no description, so the
// ruling still drops the output, exit code and duration — but the ARGUMENTS
// survive, because they are what the presentation layer's own summary
// fallback parses to render the line a descriptionless write_file call shows
// (RoboRev panel: with them dropped, "Write /tmp/x" degraded to the literal
// placeholder). Either way the row keeps metadata that nothing shows on it:
// its two clock times, so the run it folds into can say how long it took
// (spec 8.2's run line; Jesse, 2026-09-27), and its call id, which is how a
// subagent row finds the subagent its `delegate` call launched (the call
// settles at launch, so the row's state has to come from the subagent).
//
// The native attention rule outranks the summarization (D24-4's disclosed
// contract: a failed or running activity renders critical, with its full
// detail): a failed or still-running call the projector routed through its
// intent entry keeps everything, so the reader can always see why a call
// failed — the ruling covers the settled row. A failed call shows at every
// level, Chat included; a running one shows at every level but Chat, whose
// screen drops it because the live status line already shows the live step
// (transcriptPresentation.ts, conversationOnly).
function intentRow(
	entry: Extract<ProjectedEntry, { kind: "intent" }>,
	context: ProjectedRowContext,
): MobileTimelineItem | null {
	const row = rowForItem(entry.item, context);
	if (row === null || row.kind !== "activity") return row;
	if (entry.failed || row.state !== "completed") {
		return { ...row, state: entry.failed ? "failed" : row.state };
	}
	const { startedAtMs, endedAtMs, callId, summary, words, exitCode } = row.detail;
	// Its words' target names what it acted on, which its line sets in Menlo
	// under a rationale as under its own words.
	const metadata = {
		...(startedAtMs !== undefined && endedAtMs !== undefined ? { startedAtMs, endedAtMs } : {}),
		...(callId !== undefined ? { callId } : {}),
		...(words !== undefined ? { words } : {}),
		// A NONZERO exit survives the summarization: an exit-only call keeps its
		// small inline x at the compact intent level too, so the phone agrees with
		// the web about which calls wear the mark (Jesse, 2026-10-16). A clean 0
		// carries no mark, so it stays dropped with the output and duration.
		...(isNonZeroExit({ exitCode }) ? { exitCode } : {}),
	};
	// With no rationale of its own, the row keeps the step's words, read from
	// the whole step before its output goes.
	const detail =
		entry.rationale === ACTION_SUMMARY_UNAVAILABLE
			? { arguments: row.detail.arguments, ...metadata, ...(summary !== undefined ? { summary } : {}) }
			: { description: entry.rationale, ...metadata };
	return {
		...row,
		state: entry.failed ? "failed" : row.state,
		summaryOnly: true,
		detail,
	};
}

// --- per-item row construction -------------------------------------------------

function rowForItem(it: ItemModel, context: ProjectedRowContext): MobileTimelineItem | null {
	const identity = itemIdentity(it);

	// A shared-notes update steers in as its own row, never a user bubble
	// (spec 8.8): it shows at every level, since the projector keeps steering
	// at every level.
	if (it.type === "steering" && it.source === "user" && it.steeringKind === "human-note") {
		return { kind: "note", id: it.id, text: noteFromSteer(it.text), ...identity };
	}

	// Human steering shares user input's presentation.
	if (it.type === "userMessage" || (it.type === "steering" && it.source === "user")) {
		return {
			kind: "user",
			id: it.id,
			...(it.actor ? { actor: it.actor } : {}),
			text: it.text,
			...(it.type === "userMessage" && it.transcriptEntryIndex !== undefined
				? { transcriptEntryIndex: it.transcriptEntryIndex }
				: {}),
			...(it.type === "steering" ? { origin: "steered" as const } : {}),
			...identity,
		};
	}

	if (it.type === "agentMessage") {
		return {
			kind: "assistant",
			id: it.id,
			markdown: itemMarkdown(it),
			streaming: isActiveItem(it, context.turnStatus),
			...identity,
		};
	}

	// Reasoning renders as a collapsed activity, never "failed" (the web never
	// routes a reasoning item to a render failure).
	if (it.type === "reasoning") {
		const state: ActivityState = isActiveItem(it, context.turnStatus) ? "running" : "completed";
		return {
			kind: "activity",
			id: it.id,
			label: "Reasoning",
			family: "reasoning",
			state,
			detail: reasoningDetail(it),
			...identity,
		};
	}

	// A still-answerable ask_user call becomes its interactive question card.
	const question = questionRow(it, context.asks);
	if (question !== null) return { ...question, ...identity };

	if (it.type === "commandExecution") {
		return {
			kind: "activity",
			id: it.id,
			label: toolLabel(it),
			family: "tool",
			state: activityState(it, context.turnStatus),
			detail: { ...activityDetail(it), ...stepWordsOf(it, context.cwd) },
			...identity,
		};
	}

	if (it.type === "steering") {
		const notice = steeringNotice(it);
		return notice === null ? null : { ...notice, ...identity };
	}
	if (it.type === "systemMessage") return { ...systemNotice(it), ...identity };

	if (it.type === "warning") {
		const row = isInformationalWarning(it) ? informationalWarningNotice(it) : warningFailure(it);
		return row === null ? null : { ...row, ...identity };
	}

	// Unknown / forward-compatible type: a neutral collapsed activity that
	// never disappears and never exposes raw HTML.
	const state = activityState(it, context.turnStatus);
	return {
		kind: "activity",
		id: it.id,
		label: "Activity",
		family: "unknown",
		state,
		detail: { ...activityDetail(it), output: it.text || it.output },
		...identity,
	};
}

// A compact trace row for a reasoning item while the `reasoning` content flag
// is off (the shared projector's "thinking" entries). The LIVE current thought
// keeps today's content-free placeholder: label and liveness only, no detail
// body. A SETTLED thought is a completed trace row whose detail carries the
// thought text (ruling 2026-11-01: traces unfold on demand), the same shape
// the reasoning-on rows use. Liveness comes from the projector's own rule
// (the entry's live bit: turn in progress, active, tail), so a superseded
// thought mid-turn or a stale inProgress tail on a completed turn settles
// here exactly as it does on the web.
function reasoningPlaceholderRow(it: ItemModel, live: boolean): Extract<MobileTimelineItem, { kind: "activity" }> {
	return {
		kind: "activity",
		id: it.id,
		label: "Reasoning",
		family: "reasoning",
		state: live ? "running" : "completed",
		detail: live ? {} : reasoningDetail(it),
	};
}

// A critical reasoning item is always redacted when it reaches here (the
// projector only routes a reasoning item to critical while the `reasoning`
// flag is off). The neutral summary stays the row's title - the collapsed
// label (ruling 2026-11-01: the label does not change) - and the thought's
// text rides in the detail, where TimelineItem unfolds it behind the fold
// instead of showing it unconditionally.
function criticalReasoningRow(entry: Extract<ProjectedEntry, { kind: "critical" }>): MobileTimelineItem {
	const it = entry.item;
	const identity = itemIdentity(it);
	if (entry.redacted) {
		return { kind: "failure", id: it.id, title: entry.summary, detail: reasoningText(it), thought: true, ...identity };
	}
	// Defensive: a critical reasoning that is not redacted keeps its thought as
	// a failed reasoning activity.
	return {
		kind: "activity",
		id: it.id,
		label: "Reasoning",
		family: "reasoning",
		state: "failed",
		detail: reasoningDetail(it),
		...identity,
	};
}

// --- item helpers ---------------------------------------------------------------

// The daemon's shared-notes steer opens with this marker (last-resort
// provenance; agent/session_notes_selfecho.go's humanNoteSteerPrefix), followed by
// the note itself or "(whiteboard cleared)" for an emptied note. A multi-line
// note's continuation lines carry a two-space indent under the prefix
// (formatNotesField); a stored note's lines are trimmed, so removing that
// indent recovers the note exactly.
export const NOTE_STEER_PREFIX = "human updated their whiteboard: ";
export const NOTE_STEER_CLEARED = "(whiteboard cleared)";

export function noteFromSteer(text: string): string {
	const stripped = text.startsWith(NOTE_STEER_PREFIX)
		? text.slice(NOTE_STEER_PREFIX.length).replace(/\n {2}/g, "\n")
		: text;
	return stripped === NOTE_STEER_CLEARED ? "" : stripped;
}

function isAskUser(it: ItemModel): boolean {
	return it.type === "commandExecution" && it.toolName === "ask_user";
}

function itemIdentity(it: ItemModel): {
	transcriptKey?: string;
	position?: ItemModel["position"];
	turnId?: string;
} {
	return {
		...(it.transcriptKey ? { transcriptKey: it.transcriptKey } : {}),
		...(it.position ? { position: it.position } : {}),
		...(it.turnId ? { turnId: it.turnId } : {}),
	};
}

// The settled text plus any in-flight delta chunks a live reducer accumulated.
function itemMarkdown(it: ItemModel): string {
	return it.pendingText ? it.text + pendingTextJoined(it.pendingText) : it.text;
}

// A reasoning row's detail: its text, and how long the thought took. The wire
// never times reasoning, so the duration falls back to the times this phone's
// reducer saw the thought arrive and settle ("Thought for 12s").
function reasoningDetail(it: ItemModel): ActivityDetail {
	const detail = activityDetail(it);
	const observed = parsedTimes(it.observedStartedAt, it.observedCompletedAt);
	return {
		...detail,
		output: reasoningText(it),
		...(detail.durationMs === undefined && observed.start !== undefined && observed.end !== undefined
			? { durationMs: observed.end - observed.start }
			: {}),
	};
}

// A reasoning item's text as the reader sees it: the longer of the settled
// text and the joined delta summaries wins.
// Joined reasoning text, memoized per item: the projection rebuilds a live
// turn's rows on every delta, but settled items keep their object identity,
// so their joined text (O(total thought text)) is computed once. A streaming
// item is a fresh object each delta and simply misses the cache.
const reasoningTextCache = new WeakMap<ItemModel, string>();

function reasoningText(it: ItemModel): string {
	const cached = reasoningTextCache.get(it);
	if (cached !== undefined) return cached;
	const joined = joinedReasoningParagraphs(it.reasoningSummaries).join("\n\n");
	const text = joined.length > it.text.length ? joined : it.text || joined;
	reasoningTextCache.set(it, text);
	return text;
}

// The canonical blank-label behavior (D24-3's deferred delta): a toolName or
// description that is only whitespace falls through to the next candidate —
// never rendering a blank or whitespace label.
function toolLabel(it: ItemModel): string {
	return it.toolName?.trim() || (statedIntentOf(it) ?? "Tool");
}

function activityState(it: ItemModel, turnStatus: string | undefined): ActivityState {
	if (hasItemFailure(it)) return "failed";
	if (isActiveItem(it, turnStatus)) return "running";
	return "completed";
}

function activityDescription(it: ItemModel): string | undefined {
	if (statedIntentOf(it) !== undefined || !isAskUser(it)) return it.description;
	const questions = parseAskUserQuestions(it);
	if (!questions) return it.description;
	return `Questions: ${questions
		.map((question, index) => question.header.trim() || `Question ${index + 1}`)
		.join("; ")}`;
}

// A started/completed pair of timestamps as epoch milliseconds. The
// canonical duration behavior (D24-3's deferred delta): absent (both, not
// just one) when either timestamp is missing or fails to parse, instead of
// producing NaN, so durationMs, startedAtMs and endedAtMs never disagree
// about whether this item's timing is known.
function parsedTimes(startedAt: string | undefined, completedAt: string | undefined): { start?: number; end?: number } {
	const start = hubTime(startedAt);
	const end = hubTime(completedAt);
	return start === null || end === null ? {} : { start, end };
}

// A tool step's words, in parts and composed, read once from the whole step.
function stepWordsOf(it: ItemModel, cwd: string | undefined): Pick<ActivityDetail, "summary" | "words"> {
	const words = toolStepWords(it, { cwd });
	return { summary: composeStepWords(words), words };
}

/** A tool or reasoning item's expandable detail, read once from the item. */
export function activityDetail(it: ItemModel): ActivityDetail {
	const { start, end } = parsedTimes(it.startedAt, it.completedAt);
	const tasks =
		it.toolName === "task_list"
			? parseTaskListData(it.raw)?.map(({ id, status, description }) => ({ id, status, description }))
			: undefined;
	const watchEvidence = it.toolName === "job_watch" ? jobWatchEvidence(it) : undefined;
	const noteBody = it.toolName === "notes_agent_set" ? agentNoteBody(it) : undefined;
	const codeCall = it.toolName === "run_code" ? codeCallEvidence(it) : undefined;
	const send = toolFamily(it.toolName ?? "") === "message";
	const sendReply = send ? delegateSendResponse(it) : undefined;
	const sendEarlierReplies = send ? delegateSendEarlierResponses(it) : [];
	const sendWaitIgnored = send ? delegateSendWaitIgnoredReason(it) : undefined;
	const action = housekeepingAction(it.toolName ?? "", it);
	return {
		description: activityDescription(it),
		arguments: it.argumentsJSON,
		output: it.output,
		error: it.error,
		// The shared resolver: typed wire field first, the shell tool's own output
		// footer as the old-daemon fallback. Both clients read the exit through
		// this one function, so the small inline mark cannot appear on one surface
		// and not the other.
		exitCode: toolExitCode(it),
		durationMs: start !== undefined && end !== undefined ? end - start : undefined,
		callId: it.callId,
		startedAtMs: start,
		endedAtMs: end,
		...(tasks ? { tasks } : {}),
		...(watchEvidence !== undefined ? { watchEvidence } : {}),
		...(noteBody !== undefined ? { agentNote: noteBody } : {}),
		...(codeCall !== undefined ? { codeCall } : {}),
		...(sendReply !== undefined ? { sendReply } : {}),
		...(sendEarlierReplies.length > 0 ? { sendEarlierReplies } : {}),
		...(sendWaitIgnored !== undefined ? { sendWaitIgnored } : {}),
		...(action !== undefined ? { action } : {}),
	};
}

// The pending ask_user questions of one call, as its interactive card. Each
// ref carries the call's own id (AskQuestionRef.callId), the same grouping
// liveAsksFor performs.
function questionRow(
	it: ItemModel,
	asks: ReadonlyMap<string, AskQuestionRef[]> | undefined,
): Extract<MobileTimelineItem, { kind: "question" }> | null {
	if (!isAskUser(it)) return null;
	const questions = asks?.get(it.callId ?? it.id);
	if (!questions?.length) return null;
	return { kind: "question", id: it.id, questions };
}

// --- image / attachment projection ----------------------------------------------

// Attachment rows keyed by their item and index; the package resolved each
// image's src at hydrate (url, inline bytes, sha route, path, name).
function attachmentRows(itemId: string, images: ItemImage[] | undefined, prefix = ""): AttachmentRef[] | undefined {
	if (!images?.length) return undefined;
	return images.map((img, i) => ({ id: `${itemId}:${prefix}${i}`, ...img }));
}

// The attachments emitted alongside an item's row: a user message's input
// images (human steering shares the presentation), and a tool call's output
// images. The folded model item (reducer.applyNotification's mergeItemImages)
// carries the "absent/empty input images means unchanged" rule this reads.
function itemAttachments(item: ItemModel): AttachmentRef[] | undefined {
	// Human steering uses the same message and image presentation as user input.
	if (item.type === "userMessage" || (item.type === "steering" && item.source === "user")) {
		return attachmentRows(item.id, item.images);
	}
	if (item.type === "commandExecution") {
		return attachmentRows(item.id, item.outputImages, "out:");
	}
	return undefined;
}

// --- pending ask_user questions --------------------------------------------------

// The package's rule for which ask_user calls are still answerable
// (settled without error, after the last user message), grouped by call so
// each call becomes one question row.
function askQuestionsByCall(model: ThreadModel): Map<string, AskQuestionRef[]> {
	const byCall = new Map<string, AskQuestionRef[]>();
	for (const ref of liveAskQuestions(model)) {
		const questions = byCall.get(ref.callId);
		if (questions) questions.push(ref);
		else byCall.set(ref.callId, [ref]);
	}
	return byCall;
}

// liveAskQuestions memoizes each ask_user item's parse now (#1709), but it
// still rescans every turn's items per call, gated on model.askPending (#1731
// piece A round 4). Keyed on model.turns AND model.askPending, this reuses ONE
// scan for every caller that shares both: projectTimeline's own default
// argument below, and pendingQuestions (mobile-native/src/questionAnswers.ts),
// which both run against the same conversation within one publish. It does not
// make the scan itself incremental — the reducer (reducer.ts's
// mapTurn and mergeHistory) returns a new turns array on every fold,
// even when only the newest turn changed, so a delta still pays for one scan;
// this removes paying for it twice or more within that one delta.
//
// askPending has to be part of the key, not just turns: a status-only frame
// (conversation.ts's changesRows) can flip askPending while handing back the
// SAME turns reference, and a memo keyed on turns alone would serve the
// answer it cached under the OLD flag — an already-projected tool row
// staying stuck instead of becoming its question row, or the reverse.
const asksByTurns = new WeakMap<
	readonly TurnModel[],
	{ askPending: boolean; asks: ReadonlyMap<string, AskQuestionRef[]> }
>();

export function liveAsksFor(model: ThreadModel): ReadonlyMap<string, AskQuestionRef[]> {
	const cached = asksByTurns.get(model.turns);
	if (cached !== undefined && cached.askPending === model.askPending) {
		return cached.asks;
	}
	const asks = askQuestionsByCall(model);
	asksByTurns.set(model.turns, { askPending: model.askPending, asks });
	return asks;
}

// --- notice rows ------------------------------------------------------------------

const WARNING_EVENT_KINDS = new Set(["loop_detection", "turn_limit", ERROR_EVENT_KIND]);
const PRELUDE_EVENT_KINDS = new Set(["environment"]);
const DIAGNOSTIC_EVENT_KINDS = new Set(["round_timings"]);
const LIFECYCLE_EVENT_KINDS = new Set([
	"plugin_loaded",
	"skill_activated",
	"hook_completed",
	"context_compaction",
	"compaction",
	"goal_ended",
	"fork_summary",
	"tool_repair",
	"model_switch",
	// A model round that ended with streamed content or running tools nobody
	// recorded. The package shows it at every level; like the web, the phone
	// draws it as a plain notice line, not a failure.
	"interrupted",
	// The explanation a settled turn recorded for an unconfirmed outcome: the
	// harness stopped before its reply, so the row is the one account of why
	// the work may or may not have happened.
	"turn_uncertain",
	// The deleted family classified this lifecycle (its map read
	// "notes-context": "lifecycle"); the re-home dropped it and its pin with
	// the oracle (RoboRev panel) — restored here so the canonical set is not
	// narrower than the family it replaces.
	"notes-context",
	// An automatic memory refresh: a routine context injection like a
	// shared-notes snapshot, drawn by memoryContextNotice below.
	MEMORY_CONTEXT_EVENT_KIND,
]);

function systemFamily(eventKind: string | undefined): NoticeFamily {
	if (!eventKind) return "unknown-system";
	if (WARNING_EVENT_KINDS.has(eventKind)) return "warning";
	if (PROMPT_EVENT_KINDS.has(eventKind)) return "hidden-instruction";
	if (PRELUDE_EVENT_KINDS.has(eventKind)) return "system-prelude";
	if (DIAGNOSTIC_EVENT_KINDS.has(eventKind)) return "diagnostic";
	if (LIFECYCLE_EVENT_KINDS.has(eventKind)) return "lifecycle";
	if (isQuietYield({ eventKind })) return "lifecycle";
	if (eventKind === APPROVAL_DECISION_EVENT_KIND) return "approval";
	return "unknown-system";
}

// A daemon steer is instructions to the agent, never the conversation: it
// folds to what it did, and opens to what it said (spec 8.2 "System event"),
// with the label the web shows for it (steeringLabel: "System steered:
// <what it did>"). One the daemon sends as notification markup reads as its
// cards instead. A
// loop-detected or provider-failure steer is quiet too: the failure it answers
// shows as the turn's own error. The current task and the task list are left
// out, as the web leaves them: the tasks surfaces own them.
function steeringNotice(it: ItemModel): Extract<MobileTimelineItem, { kind: "notice" }> | null {
	if (isSuppressedSteeringKind(it.steeringKind)) return null;
	// A parent's message is conversation: quoted notification tags in it are
	// text, never cards, and it shows whole.
	if (isParentSteer(it.source)) {
		return {
			kind: "notice",
			id: it.id,
			origin: "steering",
			steeringKind: it.steeringKind,
			fromParent: true,
			family: "informational",
			tone: "info",
			text: it.text,
			label: steeringLabel(it.steeringKind, it.source),
		};
	}
	const notifications = steeringNotificationFragments(it.text);
	const common = {
		kind: "notice" as const,
		id: it.id,
		origin: "steering" as const,
		steeringKind: it.steeringKind,
		family: "informational" as const,
		tone: "info" as const,
	};
	if (notifications) return { ...common, text: it.text, notifications };
	return { ...common, text: stripSystemReminder(it.text), label: steeringLabel(it.steeringKind, it.source) };
}

function systemNotice(it: ItemModel): Extract<MobileTimelineItem, { kind: "notice" }> {
	// A daemon warning a human should see (not an informational one) reads in
	// the attention tone, with its hint beneath (#3387). The phone draws no
	// title chip, so the row's words are the warning's message (warningWords,
	// which falls back to its hint, then its title).
	const attention = attentionWarningNotice(it);
	if (attention) {
		return {
			kind: "notice",
			id: it.id,
			origin: "system",
			family: "warning",
			tone: "attention",
			text: attention.message,
			eventKind: "warning",
			...(attention.hint ? { hint: attention.hint } : {}),
		};
	}
	// An automatic memory refresh is its own collapsed "Refreshed my memory"
	// disclosure, never a generic lifecycle line. The decoded observation rides
	// the row only when raw.memoryContext validates; either way `text` is the
	// complete recorded message, which an opened refresh shows as its literal
	// Source. It keeps the lifecycle family, so groupTimeline leaves it a
	// standalone row rather than folding it into the internal details group;
	// the shared projector already hides it at Chat and Intent.
	if (it.eventKind === MEMORY_CONTEXT_EVENT_KIND) return memoryContextNotice(it);
	// A system family of "warning" IS the warning tone (systemFamily's own
	// first branch), so the two are derived from one classification.
	const family = systemFamily(it.eventKind);
	const tone: NoticeTone = family === "warning" ? "warning" : "system";
	const decidedAtMs = family === "approval" ? hubTime(it.startedAt) : null;
	return {
		kind: "notice",
		id: it.id,
		origin: "system",
		family,
		tone,
		// What it says: the package's systemEventWords, which the web reads too.
		...systemEventWords(it),
		...(it.eventKind ? { eventKind: it.eventKind } : {}),
		...(it.exitCode !== undefined ? { exitCode: it.exitCode } : {}),
		...(decidedAtMs !== null ? { decidedAtMs } : {}),
	};
}

// The row for a recorded automatic memory refresh. Unavailable and revoked
// carry their state on the collapsed row too, so the heading never implies a
// successful read; missing is not a broken access, so like current it reads
// only in the opened meta line, as on the web. The exact recorded Text is kept
// on the row unchanged, independent of whatever the decoded observation holds.
function memoryContextNotice(it: ItemModel): Extract<MobileTimelineItem, { kind: "notice" }> {
	const observation = parseMemoryContext(it.raw);
	const state = observation?.state;
	const label =
		state === "unavailable" || state === "revoked" ? `${MEMORY_CONTEXT_LABEL} · ${state}` : MEMORY_CONTEXT_LABEL;
	return {
		kind: "notice",
		id: it.id,
		origin: "system",
		family: "lifecycle",
		tone: "system",
		text: it.text,
		label,
		...(observation ? { memoryContext: observation } : {}),
		...(it.eventKind ? { eventKind: it.eventKind } : {}),
	};
}

// An informational warning item (a coded "no action needed" notice): one quiet
// line, as the web's WarningItem draws it, never the amber attention row
// (#3387); null when it carries nothing to show.
function informationalWarningNotice(it: ItemModel): Extract<MobileTimelineItem, { kind: "notice" }> | null {
	const words = warningWords(it.text, it.warning?.title, it.warning?.hint);
	if (words === null) return null;
	return {
		kind: "notice",
		id: it.id,
		origin: "system",
		family: "informational",
		tone: "system",
		text: words.message,
		// The web keeps the hint as hover title and VisuallyHidden text; the
		// phone has no hover, so SystemEvent draws it as a second quiet line.
		...(words.hint ? { hint: words.hint } : {}),
	};
}

// A warning's attention row, or null when it carries nothing to show (the web
// renders no row for exactly that case).
function warningFailure(it: ItemModel): Extract<MobileTimelineItem, { kind: "failure" }> | null {
	// The web's words (warningWords): its title, or "Warning", over its
	// message and hint.
	const words = warningWords(it.text, it.warning?.title, it.warning?.hint);
	if (words === null) return null;
	return {
		kind: "failure",
		id: it.id,
		title: words.title ?? "Warning",
		detail: joinWarningParts([words.message, words.hint]),
		attention: true,
	};
}

// --- clustering pass --------------------------------------------------------------
// Merge consecutive activity rows that share a cluster family into a single
// activity row keyed by the first member. The cluster state is running if any
// member is running; otherwise completed (failed members never join a run,
// so a cluster is never failed).

interface PreActivity {
	family: string;
	item: Extract<MobileTimelineItem, { kind: "activity" }>;
}

// One run of consecutive same-family activities becomes one row: its first
// member's identity and detail, running if any member runs, with the members
// carried for the renderer that expands them. A run of one is that row itself.
// The caller groups by family (projectTimeline's flushActivityRun), so this is
// handed a homogeneous run and does no regrouping of its own.
function clusterActivityRun(run: PreActivity[]): Extract<MobileTimelineItem, { kind: "activity" }> | undefined {
	const first = run[0]?.item;
	if (first === undefined) return undefined;
	if (run.length === 1) return first;
	const state: ActivityState = run.some((p) => p.item.state === "running") ? "running" : "completed";
	const members: ActivityMember[] = run.map(({ item }) => ({
		id: item.id,
		label: item.label,
		family: item.family,
		state: item.state,
		detail: item.detail,
		...(item.summaryOnly ? { summaryOnly: item.summaryOnly } : {}),
		...(item.transcriptKey ? { transcriptKey: item.transcriptKey } : {}),
		...(item.position ? { position: item.position } : {}),
		...(item.turnId ? { turnId: item.turnId } : {}),
	}));
	return { ...first, state, members };
}

// --- timeline projection -------------------------------------------------------------

// The config a config-less projection defaults to. Full content with every
// row-relevant advanced gate open is exactly "the projector hides nothing":
// prompt events, round timings, system events and every hook exit all
// survive, so the delegation is invisible to the locked seam's callers that
// have no config yet (the service's projection before the hub's settings
// load, and any host that never supplies one). tokenCounts and estimatedCost
// never gate a row (metadata only), so they stay at their shipped defaults.
const PROJECT_EVERYTHING_CONFIG: TranscriptDisplayConfigV1 = makeTranscriptDisplayConfig(
	{ kind: "preset", level: "full" },
	{ roundTimings: true, systemEvents: true, promptEvents: true, hookExits: "all" },
);

// One projected row before clustering, carrying whether it may still be merged
// into a run and any attachments it emitted alongside itself.
interface Ordered {
	type: "final" | "activity";
	item: MobileTimelineItem;
	pre?: PreActivity;
	attachments?: AttachmentRef[];
}

// One turn's rows, and what outside the turn they depended on.
interface TurnRows {
	entries: Ordered[];
	// A turn's own items decide its rows, with one exception: whether an ask_user
	// call is still answerable is a whole-model question (a later turn's user
	// message answers an earlier ask — deriveAskQuestions.ts). Each entry records
	// the calls this turn consumed and whether they were answerable, so the rows
	// are reused only while that still holds. The rows also depend on the config
	// they were projected under — which items exist as entries at all is the
	// projector's decision at that config — so the per-turn map below is
	// keyed by the config's value (the fingerprint): a caller re-resolving an
	// equal config per publish (resolveEffectiveConfig builds a fresh object
	// every call) still hits the cache, and a config whose value changed
	// re-derives the turn.
	askState: Array<[string, boolean]>;
}

// The cluster family one projected row joins. Failed tools and failed unknown
// items never merge (each failed call is its own attention row, exactly the
// pre-re-home family rules); reasoning rows — the live-thought placeholder
// included — merge under one family; completed tools merge under "tool".
function clusterFamilyFor(entry: ProjectedEntry, row: Extract<MobileTimelineItem, { kind: "activity" }>): string {
	if (row.state === "failed" && (row.family === "tool" || row.family === "unknown")) {
		return `failed:${row.id}`;
	}
	if (row.family === "reasoning") return "unknown:reasoning";
	if (row.family === "tool") return "tool";
	return `unknown:${entry.item.type}`;
}

// The attachments emitted alongside an entry's row: the item mapping's own
// rule (itemAttachments) for the kinds that carry them, none for the
// content-free placeholder and the redacted critical failure.
function attachmentsFor(entry: ProjectedEntry, turnStatus: string | undefined): AttachmentRef[] | undefined {
	switch (entry.kind) {
		case "item":
		case "critical":
			if (entry.kind === "critical" && entry.item.type === "reasoning" && entry.redacted) {
				return undefined;
			}
			return itemAttachments(entry.item);
		case "intent":
			// Review round 3 (Low): the attachments ARE output — a settled
			// summarized call drops its images with its text (the same
			// summaryOnly condition intentRow applies), while a failed or
			// still-running call keeps everything per the attention
			// carve-out.
			if (!entry.failed && activityState(entry.item, turnStatus) === "completed") {
				return undefined;
			}
			return itemAttachments(entry.item);
		default:
			return undefined;
	}
}

// Per-turn rows, keyed on the TurnModel reference. The reducer hands a turn back
// UNTOUCHED — by reference — when a frame did not change it (reducer.ts's mapTurn
// and mergeHistory), so a delta into the newest turn leaves every older
// turn's rows exactly as they were. Re-deriving them per frame is the transcript's
// whole width of work — the shared projector's classification scan for the turn
// plus this module's row construction, which still pays a JSON parse per ask and
// two Date.parse calls per timed tool call — for one item's text. A WeakMap so a
// dropped turn's rows go with it. A cache hit skips BOTH halves for that turn:
// the turn is projected alone (see rowsForProjectedTurn), so the projector's
// whole-transcript bookkeeping — anchors, visibleItems, eligibleDisclosureIds —
// is only ever allocated for turns whose rows are actually being re-derived.
// That per-turn slicing is sound because the projector's decisions are
// turn-local (decisionFor reads the item, its turn, and the config); if the
// projector ever went cross-turn, this cache would need a whole-model call.
// RoboRev panel: one row set PER LIVE FINGERPRINT, not one per turn — a
// level-carrying publish alternates configs over every turn (the user's
// level for the display rows, show-everything for the retention window,
// retentionWindowItems), and a single slot would thrash: every publish
// would re-derive the whole transcript's width. The live set a store
// alternates is its display config plus the show-everything window, and a
// recently-retired level still deserves its slot back on a switch-back —
// only a fourth distinct fingerprint evicts, oldest first.
const turnRowCache = new WeakMap<TurnModel, Map<string, TurnRows>>();

function rowsForProjectedTurn(
	model: ThreadModel,
	turn: TurnModel,
	asks: ReadonlyMap<string, AskQuestionRef[]>,
	config: TranscriptDisplayConfigV1,
	fingerprint: string,
): Ordered[] {
	const cached = turnRowCache.get(turn)?.get(fingerprint);
	if (cached !== undefined && cached.askState.every(([callId, answerable]) => asks.has(callId) === answerable)) {
		return cached.entries;
	}
	// Project this turn alone. One turn in, one ProjectedTurn out, carrying the
	// same entries a whole-model call yields for this turn (the decisions are
	// turn-local). The slice's entry.sourceIndex restarts at 0 per turn where a
	// whole-model call counts across turns — the row mapping never reads it.
	const [projected] = projectThread({ ...model, turns: [turn] }, config).turns;
	if (projected === undefined) return [];
	const entries: Ordered[] = [];
	const askState: Array<[string, boolean]> = [];
	const keyed = new Set<string>();
	const turnError = turn.error ? (turn.error as NonNullable<Turn["error"]>) : undefined;
	for (const entry of projected.entries) {
		// A failed turn's error shows once, as the failure row at its end, which
		// carries the one action (spec 8.2 "Error"). A reload also carries the
		// failure as an error systemMessage (apptranscript's TurnFailure item),
		// which would say it a second time. Only that echo goes: another error
		// in the same turn is news of its own.
		if (echoesTurnError(entry.item, turnError)) continue;
		if (isAskUser(entry.item)) {
			const callId = entry.item.callId ?? entry.item.id;
			askState.push([callId, asks.has(callId)]);
		}
		const plain = projectedRow(entry, { turnStatus: turn.status, asks, cwd: model.cwd });
		if (plain === null) continue;
		const row = withRowKey(plain, entry.item, keyed);
		// Only an activity row joins a cluster run; everything else is final.
		if (row.kind === "activity") {
			entries.push({
				type: "activity",
				item: row,
				pre: { family: clusterFamilyFor(entry, row), item: row },
				attachments: attachmentsFor(entry, turn.status),
			});
		} else {
			entries.push({
				type: "final",
				item: row,
				attachments: attachmentsFor(entry, turn.status),
			});
		}
	}
	// A turn error produces a failure item at the end of that turn's rows.
	if (turnError) {
		entries.push({
			type: "final",
			item: failureItem(turnError, turn.id),
		});
	}
	let slots = turnRowCache.get(turn);
	if (slots === undefined) {
		slots = new Map();
		turnRowCache.set(turn, slots);
	}
	slots.set(fingerprint, { entries, askState });
	if (slots.size > 3) {
		const oldest = slots.keys().next().value;
		if (oldest !== undefined) slots.delete(oldest);
	}
	return entries;
}

// A streaming reply is an overlay item ("stream:<round>/<attempt>:agentMessage")
// until its round is recorded, when it becomes a history item with a new id and
// a transcript key. Both carry the round's id, so the reply keys by its round
// and keeps one key through the change: the list doesn't remount it, and a
// reading position or a "new below" count taken on it still finds it. Only the
// round's first reply takes the round's key, since a round can record two
// replies (text before and after a tool call); the later one keeps its own.
//
// A communicate preview is the same story told with the call's id: the preview
// ("preview:<callId>") and the message it records (a call id on the recorded
// item) share one key, so the preview keeps its row when the message is
// recorded. A call-bearing reply takes the call's key, never the round's, so it
// leaves the round's key to the round's own stream. The key is for display and
// reading positions only: timelineIdentity, which the store's merges use, stays
// transcriptKey-first.
function withRowKey(row: MobileTimelineItem, item: ItemModel, keyed: Set<string>): MobileTimelineItem {
	if (row.kind !== "assistant") return row;
	let field: "callKey" | "roundKey";
	let key: string;
	if (item.callId) {
		field = "callKey";
		key = `call:${item.callId}:agentMessage`;
	} else if (item.roundId) {
		field = "roundKey";
		key = `round:${item.roundId}:agentMessage`;
	} else {
		return row;
	}
	if (keyed.has(key)) return row;
	keyed.add(key);
	return { ...row, [field]: key };
}

// An attachments row's fields, before it takes its place in the timeline.
type AttachmentsRowFields = Omit<Extract<MobileTimelineItem, { kind: "attachments" }>, "kind">;

// The attachments row that follows the row which produced it. It points back at
// its source by transcript key, so a page or a reread that reissues the source
// under a new wire id does not orphan its images. An activity's images name the
// source's id when it has no key — a clustered member's row can be rebuilt around
// a different member, and the id is then the only handle left — while any other
// row leaves the field off and lets the reader of the row derive it from the
// row's own id (state/conversation.ts's attachmentSourceId).
function attachmentsRow(
	source: MobileTimelineItem,
	attachments: AttachmentRef[],
	fallbackToId = false,
): AttachmentsRowFields {
	const key = source.transcriptKey ?? (fallbackToId ? source.id : undefined);
	return {
		id: `${source.id}:attachments`,
		items: attachments,
		...(key === undefined ? {} : { sourceTranscriptKey: key }),
		...(source.turnId ? { turnId: source.turnId } : {}),
	};
}

export function projectTimeline(
	model: ThreadModel,
	// The answerable asks, when the caller has already derived them.
	asks: ReadonlyMap<string, AskQuestionRef[]> = liveAsksFor(model),
	// Which items exist as rows at all is the shared projector's decision at
	// this config; a caller that has none keeps the show-everything default.
	config: TranscriptDisplayConfigV1 = PROJECT_EVERYTHING_CONFIG,
): MobileTimelineItem[] {
	// The shared projector owns visibility and ordering — which entries exist
	// at this config, in turn and item order — and projectedRow maps each
	// surviving entry onto the row the phone renders, carrying whether it is
	// a final item or a clusterable activity pre-item. Attachments emitted
	// alongside an item follow that item in the timeline. Rows already
	// derived for an unchanged turn come from the cache above — and with them
	// that turn's classification scan, which only a cache miss pays (see
	// rowsForProjectedTurn); clustering then runs over the whole result,
	// because a run of activities can span a turn boundary.
	const fingerprint = configFingerprint(config);
	const ordered: Ordered[] = [];
	for (const turn of model.turns) {
		// The session's directory shapes a shell step's summary, so a turn's
		// cached rows are its rows for this directory.
		ordered.push(...rowsForProjectedTurn(model, turn, asks, config, `${fingerprint}\u0000${model.cwd}`));
	}

	// Second pass: cluster consecutive activity rows that share a family, then
	// rebuild the timeline in original order.
	const items: MobileTimelineItem[] = [];
	let activityRun: PreActivity[] = [];
	let activityAttachments: AttachmentsRowFields[] = [];

	const flushActivityRun = () => {
		if (activityRun.length === 0) return;
		const clustered = clusterActivityRun(activityRun);
		if (clustered !== undefined) items.push(clustered);
		for (const attachment of activityAttachments) {
			items.push({ kind: "attachments", ...attachment });
		}
		activityRun = [];
		activityAttachments = [];
	};

	for (const entry of ordered) {
		if (entry.type === "activity" && entry.pre) {
			const last = activityRun[activityRun.length - 1];
			if (last && last.family === entry.pre.family) {
				activityRun.push(entry.pre);
			} else {
				flushActivityRun();
				activityRun = [entry.pre];
			}
			if (entry.attachments && entry.attachments.length > 0) {
				activityAttachments.push(attachmentsRow(entry.item, entry.attachments, true));
			}
		} else {
			flushActivityRun();
			items.push(entry.item);
		}
		// Attachments follow the item that produced them.
		if (!(entry.type === "activity" && entry.pre) && entry.attachments && entry.attachments.length > 0) {
			items.push({ kind: "attachments", ...attachmentsRow(entry.item, entry.attachments) });
		}
	}
	flushActivityRun();

	return items;
}

// The seam's whole-conversation projection: the package model plus the rows
// projected from its turns at the caller's display config.
export function projectConversation(
	model: ThreadModel,
	asks: ReadonlyMap<string, AskQuestionRef[]> = liveAsksFor(model),
	config: TranscriptDisplayConfigV1 = PROJECT_EVERYTHING_CONFIG,
): MobileConversation {
	return { ...model, items: projectTimeline(model, asks, config) };
}

// --- failure rows ----------------------------------------------------------------

function failureItem(
	error: NonNullable<Turn["error"]>,
	turnID: string,
): Extract<MobileTimelineItem, { kind: "failure" }> {
	const title = error.title ?? error.message;
	const parts = [error.message];
	if (error.hint) parts.push(error.hint);
	if (error.additionalDetails) parts.push(error.additionalDetails);
	return {
		kind: "failure",
		// The id names the turn only, never the error's prose: rowsForTurn calls
		// this once per turn (at most one error per turn), so turnID alone is
		// already unique, and the display bound (mobile-native/src/conversation/state/conversation.ts)
		// cuts title/detail but not id — an id built from unbounded prose would
		// stay oversized forever in timelineIdentity, page-ownership sets, list
		// keys and this row's own JSON serialization.
		id: failureRowIdentity(turnID),
		title,
		detail: parts.join("\n"),
		...(turnID ? { turnId: turnID } : {}),
	};
}

// The identity a turn's failure row carries — the turn id under the
// failure: prefix. Exported because the store's page-ownership checks read the
// same identity loadOlder recorded for a paginated failure row (the
// failure row is the turn's, not an item's, so this is the one spelling
// both sides must agree on).
export function failureRowIdentity(turnID: string): string {
	return `failure:${turnID}`;
}

// --- row identity -----------------------------------------------------------------
// Which row is which, for every consumer that has to decide whether two rows are
// the same row: the store's page merge and its cap bookkeeping, and any reader
// deduping a reissued row. transcriptKey first, because the hub reissues an item
// under a new wire id while its transcript key stands.

export function attachmentSourceId(item: MobileTimelineItem): string | null {
	return item.kind === "attachments" && item.id.endsWith(":attachments")
		? item.id.slice(0, -":attachments".length)
		: null;
}

export function attachmentSourceIdentity(item: MobileTimelineItem): string | null {
	return item.kind === "attachments" ? (item.sourceTranscriptKey ?? attachmentSourceId(item)) : null;
}

export function timelineIdentity(item: MobileTimelineItem): string {
	return item.transcriptKey ?? item.id;
}

// The canonical identity of a clustered activity member — the same
// transcriptKey-first rule timelineIdentity applies to a top-level row.
export function activityIdentity(activity: ActivityMember): string {
	return activity.transcriptKey ?? activity.id;
}

// The identities a row IS: its own, plus every clustered member's. Distinct
// from timelineIdentities, which also carries the identity of the row an
// attachment belongs to — an attachment is not a duplicate of its source.
export function ownTimelineIdentities(item: MobileTimelineItem): Set<string> {
	const identities = new Set([timelineIdentity(item)]);
	if (item.kind === "activity" && item.members) {
		for (const member of item.members) {
			identities.add(activityIdentity(member));
		}
	}
	return identities;
}

export function timelineIdentities(item: MobileTimelineItem): Set<string> {
	const identities = ownTimelineIdentities(item);
	const source = attachmentSourceIdentity(item);
	if (source !== null) identities.add(source);
	return identities;
}

// --- display bounds: limits and truncation helpers (centralized) ------------------
// What a row may cost the reader's device. The store applies these on every
// publish; they live here with the row shape they cut.

export const MAX_ITEM_BYTES = 64 * 1024; // 64 KiB in UTF-8 bytes
export const TRUNCATION_MARKER = "… truncated";
export const RETAINED_ITEM_CAP = 500;

// Truncate a string to maxBytes in UTF-8, ending with "… truncated" exactly
// once whenever the limit is large enough to hold the marker. Iterates
// Unicode scalar values (not UTF-16 code units) so no surrogate pairs are
// split and no U+FFFD replacement chars are produced. The result never
// exceeds maxBytes.
const textEncoder = new TextEncoder();
const markerBytes = textEncoder.encode(TRUNCATION_MARKER);

// UTF-8 byte length without materialising the bytes: every publish asks this of
// every retained row, and all but the oversized ones only need the answer, not
// the encoding. Counting code points is O(length) with no allocation, where
// TextEncoder.encode allocates a byte array as large as the text (and the row that
// is 64 KiB of text allocates it on every publish).
function utf8Length(text: string): number {
	let bytes = 0;
	for (const cp of text) {
		const code = cp.codePointAt(0) ?? 0;
		bytes += code < 0x80 ? 1 : code < 0x800 ? 2 : code < 0x10000 ? 3 : 4;
	}
	return bytes;
}

export function truncateText(text: string, maxBytes: number): string {
	if (utf8Length(text) <= maxBytes) return text;
	// The byte limit is the hard contract: the marker is best effort. Every
	// publish re-applies this to whatever text a row carries, so a limit too
	// small to hold the marker yields the longest prefix that fits, with no
	// marker, rather than a marker that busts the limit.
	const fitsMarker = maxBytes >= markerBytes.length;
	const marker = fitsMarker ? TRUNCATION_MARKER : "";
	const markerLength = fitsMarker ? markerBytes.length : 0;
	const targetBytes = Math.max(0, maxBytes - markerLength);
	// Iterate code points (for...of iterates Unicode scalar values) to find
	// the longest prefix whose UTF-8 encoding fits within targetBytes. This
	// avoids splitting surrogate pairs and never produces U+FFFD.
	let byteLen = 0;
	let cutIdx = 0;
	for (const cp of text) {
		const cpBytes = utf8Length(cp);
		if (byteLen + cpBytes > targetBytes) break;
		byteLen += cpBytes;
		cutIdx += cp.length;
	}
	return text.slice(0, cutIdx) + marker;
}

// One text field, cut to the display bound.
export type BoundText = (text: string) => string;

// Apply the bound to an activity detail's text-bearing fields (description,
// arguments, output, error). Shared by an activity's own top-level detail and
// each of its clustered members' details, so both are bounded the same way. The
// description is the summary line a collapsed row shows
// (mobile-native/src/transcriptPresentation.ts's actionSummary), so it is read
// as much as the output is.
// A step's words, each part cut to the bound like the summary they compose
// (a command can run long); the source words when nothing was cut.
function boundWords(words: StepWords, bound: BoundText): StepWords {
	const verb = bound(words.verb);
	const target = words.target === undefined ? undefined : bound(words.target);
	const after = words.after === undefined ? undefined : bound(words.after);
	const detail = words.detail === undefined ? undefined : bound(words.detail);
	if (verb === words.verb && target === words.target && after === words.after && detail === words.detail) return words;
	return {
		verb,
		...(target === undefined ? {} : { target }),
		...(after === undefined ? {} : { after }),
		...(detail === undefined ? {} : { detail }),
	};
}

// Bound each entry of a list, handing back the source list when no entry
// changed, so a row keeps its identity across publishes (see truncateItem).
function boundEach<T>(list: readonly T[], boundOne: (entry: T) => T): readonly T[] {
	const bounded = list.map(boundOne);
	return bounded.every((entry, index) => entry === list[index]) ? list : bounded;
}

function truncateActivityDetail(detail: ActivityDetail, bound: BoundText): ActivityDetail {
	const description = detail.description ? bound(detail.description) : detail.description;
	const summary = detail.summary ? bound(detail.summary) : detail.summary;
	const words = detail.words ? boundWords(detail.words, bound) : detail.words;
	const args = detail.arguments ? bound(detail.arguments) : detail.arguments;
	const output = detail.output ? bound(detail.output) : detail.output;
	const error = detail.error ? bound(detail.error) : detail.error;
	const watchEvidence = detail.watchEvidence ? bound(detail.watchEvidence) : detail.watchEvidence;
	const sendReply = detail.sendReply ? bound(detail.sendReply) : detail.sendReply;
	const sendEarlierReplies = detail.sendEarlierReplies
		? boundEach(detail.sendEarlierReplies, (reply) => {
				const text = bound(reply.text);
				return text === reply.text ? reply : { ...reply, text };
			})
		: detail.sendEarlierReplies;
	const sendWaitIgnored = detail.sendWaitIgnored ? bound(detail.sendWaitIgnored) : detail.sendWaitIgnored;
	const action = detail.action ? bound(detail.action) : detail.action;
	// Nothing was cut: hand back the source detail so a settled row keeps its
	// identity across publishes (see truncateItem).
	if (
		description === detail.description &&
		summary === detail.summary &&
		words === detail.words &&
		args === detail.arguments &&
		output === detail.output &&
		error === detail.error &&
		watchEvidence === detail.watchEvidence &&
		sendReply === detail.sendReply &&
		sendEarlierReplies === detail.sendEarlierReplies &&
		sendWaitIgnored === detail.sendWaitIgnored &&
		action === detail.action
	) {
		return detail;
	}
	return {
		...detail,
		description,
		summary,
		words,
		arguments: args,
		output,
		error,
		watchEvidence,
		sendReply,
		sendEarlierReplies,
		sendWaitIgnored,
		action,
	};
}

// One question's prose and option text, bounded like every other row's:
// header, question, why, ifUnanswered, and every option's label and
// description (AskUserOption.description is a required string, never
// undefined). Used only by
// truncateItem's "question" case below: the DISPLAY rows a reader scrolls
// carry these cut copies. Nothing that answers a question reads them —
// mobile-native's pendingQuestions (questionAnswers.ts) asks the model for
// the canonical refs through liveAsksFor, the same call these rows were
// projected from — so a submitted answer always names exactly the label the
// agent offered, never a cut remnant, and two options sharing a prefix
// longer than the bound stay distinguishable to the answer composer.
export function boundQuestion(question: AskQuestionRef, bound: BoundText): AskQuestionRef {
	const header = bound(question.header);
	const text = bound(question.question);
	const why = question.why === undefined ? undefined : bound(question.why);
	const ifUnanswered = question.ifUnanswered === undefined ? undefined : bound(question.ifUnanswered);
	const options = question.options.map((option) => {
		const label = bound(option.label);
		const description = bound(option.description);
		return label === option.label && description === option.description ? option : { ...option, label, description };
	});
	// Nothing was cut: hand back the source question so a settled row keeps its
	// identity across publishes (see truncateItem).
	if (
		header === question.header &&
		text === question.question &&
		why === question.why &&
		ifUnanswered === question.ifUnanswered &&
		options.every((option, index) => option === question.options[index])
	) {
		return question;
	}
	return {
		...question,
		header,
		question: text,
		...(why === undefined ? {} : { why }),
		...(ifUnanswered === undefined ? {} : { ifUnanswered }),
		options,
	};
}

// Apply the bound to every text a row carries for the reader. Native transcript
// projection expands a clustered activity's members directly, so each member's
// own detail is bounded too — not just the cluster's top-level detail (the first
// member's). A pasted user message, a daemon notice and a tool failure's stack
// are as large as anything that streams, so each kind that carries prose is here.
// When the bound cuts nothing (the common case: every settled row is already
// under the limit, and the store's caching bound returns its input unchanged),
// the row is returned by reference. capAndTruncate runs on every publish, so
// cloning here would discard the row identity the per-turn cache
// (rowsForProjectedTurn) hands an untouched turn's rows, allocating a fresh
// row per retained row per frame while streaming.
export function truncateItem(item: MobileTimelineItem, bound: BoundText): MobileTimelineItem {
	switch (item.kind) {
		case "user":
		case "note":
		case "notice": {
			const text = bound(item.text);
			return text === item.text ? item : { ...item, text };
		}
		case "assistant": {
			const markdown = bound(item.markdown);
			return markdown === item.markdown ? item : { ...item, markdown };
		}
		case "failure": {
			const title = bound(item.title);
			const detail = bound(item.detail);
			return title === item.title && detail === item.detail ? item : { ...item, title, detail };
		}
		case "question": {
			const questions = item.questions.map((question) => boundQuestion(question, bound));
			return questions.every((question, index) => question === item.questions[index]) ? item : { ...item, questions };
		}
		case "activity": {
			// The label is rendered twice on the phone — the disclosure line and its
			// accessibility label (mobile-native/src/TimelineItem.tsx) — so it is
			// bounded like the detail it heads, for the row and for every member.
			const label = bound(item.label);
			const detail = truncateActivityDetail(item.detail, bound);
			const sourceMembers = item.members;
			const members = sourceMembers?.map((member) => {
				const memberLabel = bound(member.label);
				const memberDetail = truncateActivityDetail(member.detail, bound);
				return memberLabel === member.label && memberDetail === member.detail
					? member
					: { ...member, label: memberLabel, detail: memberDetail };
			});
			if (
				label === item.label &&
				detail === item.detail &&
				(members === undefined || members.every((member, index) => member === sourceMembers?.[index]))
			) {
				return item;
			}
			return {
				...item,
				label,
				detail,
				...(members ? { members } : {}),
			};
		}
		case "attachments": {
			// Only the display name is bounded — it is plain display text the
			// renderer inserts into accessibility labels and modal copy. src is a
			// data URI or a resolved fetch URL, and cutting it yields something the
			// renderer cannot decode, so it passes through verbatim.
			const items = item.items.map((attachment) => {
				const name = attachment.name ? bound(attachment.name) : attachment.name;
				return name === attachment.name ? attachment : { ...attachment, name };
			});
			return items.every((attachment, index) => attachment === item.items[index]) ? item : { ...item, items };
		}
		default:
			// A forward-compatible row kind: nothing here knows its fields, so it
			// passes through untouched rather than guessed at.
			return item;
	}
}

// Enforce the 500-item retained cap. Always retains the NEWEST items (end
// of array) so the live tail is preserved for interactive scrolling.
//
// The projector always emits an attachment immediately after the row it
// belongs to, so a source/attachment pair can only ever straddle the cut at
// the front of the slice — an attachment kept while its source, one slot
// earlier, was not. Dropping the source and leaving the attachment is worse
// than dropping both: the orphan's lingering identity (timelineIdentities
// exposes an attachment's source alongside its own) makes loadOlder treat a
// genuine older-page copy of that source as an already-seen duplicate
// (conversation.ts's F10 admission rule), permanently refusing to recover
// it. Drop every leading attachment whose source did not survive the cut.
export function capItems(items: MobileTimelineItem[]): MobileTimelineItem[] {
	if (items.length <= RETAINED_ITEM_CAP) return items;
	const sliced = items.slice(items.length - RETAINED_ITEM_CAP);
	// The identity set is only ever consulted for a leading run of orphaned
	// attachments (the loop below breaks the moment sliced[orphaned] is not an
	// attachment) — skip building it over all 500 rows on the common publish
	// where the cut did not land on an attachment at all.
	if (attachmentSourceIdentity(sliced[0]) === null) return sliced;
	const keptIds = new Set(sliced.flatMap((item) => [...ownTimelineIdentities(item)]));
	let orphaned = 0;
	while (orphaned < sliced.length) {
		const sourceId = attachmentSourceIdentity(sliced[orphaned]);
		if (sourceId === null || keptIds.has(sourceId)) break;
		orphaned++;
	}
	return orphaned === 0 ? sliced : sliced.slice(orphaned);
}
