// The live status line's one line while the agent works (spec 8.3), and the counts
// behind its pulse meter (spec 16.4). Built from what the session already
// holds: the running turn's items, the model's retry state, and lastFrameAt,
// which the package's reducer restamps on every streamed frame
// (appwire-client/typescript/model.ts). The running-subagent count is the
// hub's, taken as the Board's row takes it (spec 13.1), with the session's own
// delegates as the last resort.
import {
	codeCallEvidence,
	compactDuration,
	formatTokenCount,
	isActiveItem,
	isInProgressStatus,
	isStuck,
	parseTimestampMs,
	pendingTextJoined,
	statedIntentOf,
	toolFamily,
	toolStepProgress,
	type ItemModel,
	type ModelRetryState,
	type NavigationSessionSummary,
	type SessionActivity,
	type ThreadModel,
} from "@evener/appwire-client";
import { runningSubagentCount } from "../subagents/subagentModel";
import { AGENT_QUIET_AFTER_MS, quietOrWorking, waitingOnSubagents } from "@evener/appwire-client/state/navigation";
import { PULSE_BARS } from "../board/pulse";

export interface TrayLine {
	text: string;
	/** Amber ink: the agent may be stuck. */
	attention: boolean;
	/** The text already ends in its own clock ("Running go test · 42s"), so a
	 * surface that would append an elapsed time adds none. */
	timed?: boolean;
}

export type TraySource = Pick<
	ThreadModel,
	"status" | "turns" | "activeTurnId" | "runningTurnId" | "delegates" | "modelRetry" | "lastFrameAt"
> & {
	/** The session's directory, which a running command's leading cd to it
	 * only repeats. */
	cwd?: string;
};

interface Step {
	text: string;
	startedAt?: number;
	waitsOnSubagents: boolean;
	/** The step names its own live progress (a running code cell's phase or
	 * stated intent), which describes work happening now rather than an
	 * earlier completed tool's intent. */
	preferProgress?: boolean;
}

// An intent-less delegating or job step falls back to what it waits on.
const WAITING_TOOLS = new Set(["delegate", "delegate_send", "job_watch", "job_status", "job_list"]);

/** activity is the hub's live read for this session (evener/activity/read),
 * when the screen holds a fresh one; row is the session's navigation row, when
 * the screen has it. */
export function trayLine(
	session: TraySource,
	now: number,
	activity?: SessionActivity,
	row?: NavigationSessionSummary,
): TrayLine | null {
	if (session.status.type !== "active") return null;
	const step = currentStep(session);
	// A running code cell's phase, or the model's intent for it, is what the
	// agent is doing now; the newest completed tool's intent describes work
	// already done, so it does not win over live code progress.
	if (step?.preferProgress) return stepLine(step, now);
	const intent = latestToolIntent(session);
	if (intent) return { text: intent, attention: false };
	const silence = now - session.lastFrameAt;
	// The Board row's precedence (attention.ts's whyLine): the activity
	// read's running-subagent count, else the row's tally (S3). The session's
	// own delegates are the last resort (a subagent's screen, or a hub with
	// neither). Every delegate is owned by the root, so a root lists its whole
	// tree and a subagent lists none.
	const running = activity?.runningSubagents ?? row?.subagents?.running ?? runningSubagents(session);
	const stuck = isStuck(silence, running);
	// A retry the hub reported explains the silence (modelRetry deliberately
	// leaves lastFrameAt alone, model.ts), so it wins, as on the web
	// (liveness.ts's describeLiveness). When the shared stuck rule fires the
	// line adds the silence and turns amber. A first attempt is gated behind
	// the ordinary quiet threshold too (the web's retryKnownEarly = retry.attempt
	// >= 2): a retry that resolves on its next try shouldn't flash across the
	// tray, but from the second attempt on, the retry is known information and
	// always wins.
	if (session.modelRetry && (silence >= AGENT_QUIET_AFTER_MS || session.modelRetry.attempt >= 2)) {
		const retry = retryText(session.modelRetry);
		return stuck
			? { text: `${retry} · no updates for ${compactDuration(silence)}`, attention: true, timed: true }
			: { text: retry, attention: false };
	}
	// An agent waiting on subagents is never stuck (Jesse's ruling on S5): a
	// subagent inside one long model call sends nothing for minutes. Quiet
	// below is unreachable while one runs, since every path with a running
	// subagent returns first.
	if (stuck) return { text: `May be stuck · no updates for ${compactDuration(silence)}`, attention: true, timed: true };
	if (running > 0 && (!step || step.waitsOnSubagents)) return { text: waitingOnSubagents(running), attention: false };
	if (step) return stepLine(step, now);
	// quietOrWorking reads "Quiet 40s" once past the quiet threshold (its own
	// compact duration) and "Working" before it, so only the former is timed.
	return { text: quietOrWorking(silence), attention: false, timed: silence >= AGENT_QUIET_AFTER_MS };
}

function stepLine(step: Step, now: number): TrayLine {
	return {
		// The hub's startedAt against this phone's clock: a small skew is
		// tolerable in a running clock, and a negative one reads 0s.
		text: step.startedAt === undefined ? step.text : `${step.text} · ${compactDuration(now - step.startedAt)}`,
		attention: false,
		timed: step.startedAt !== undefined,
	};
}

function retryText(retry: ModelRetryState): string {
	const cause = retry.errorClass === "rate_limit" ? "rate limited" : "provider error";
	// A hub too old to send attemptCap reports 0; no denominator beats a false one.
	const attempt = retry.attemptCap > 0 ? `attempt ${retry.attempt} of ${retry.attemptCap}` : `attempt ${retry.attempt}`;
	return `Retrying · ${cause} · ${attempt}`;
}

function runningTurn(session: TraySource) {
	return session.turns.find((turn) => turn.id === session.runningTurnId && isInProgressStatus(turn.status));
}

function latestToolIntent(session: TraySource): string | null {
	const turn = runningTurn(session);
	if (!turn) return null;
	for (let index = turn.items.length - 1; index >= 0; index -= 1) {
		const item = turn.items[index];
		if (item?.type !== "commandExecution") continue;
		const intent = item.description;
		if (statedIntentOf(item) !== undefined) return intent ?? null;
	}
	return null;
}

function currentTurn(session: TraySource) {
	return runningTurn(session) ?? session.turns.find((turn) => turn.id === session.activeTurnId) ?? session.turns.at(-1);
}

function currentStep(session: TraySource): Step | null {
	const turn = currentTurn(session);
	if (!turn) return null;
	for (let index = turn.items.length - 1; index >= 0; index -= 1) {
		const item = turn.items[index];
		if (!item || !isActiveItem(item, turn.status)) continue;
		const step = stepFor(item, session.cwd);
		if (step) return step;
	}
	return null;
}

const RUNNING_A_COMMAND = "Running a command";

function stepFor(item: ItemModel, cwd: string | undefined): Step | null {
	if (item.type === "reasoning") {
		const tokens = thinkingTokens(item);
		return {
			text: tokens > 0 ? `Thinking… · ${formatTokenCount(tokens)} tokens` : "Thinking…",
			waitsOnSubagents: false,
		};
	}
	if (item.type === "agentMessage") return { text: "Writing…", waitsOnSubagents: false };
	if (item.type !== "commandExecution") return null;
	const progress = toolStepProgress(item, { cwd });
	const intent = statedIntentOf(item);
	const family = toolFamily(item.toolName ?? "");
	const namesCommand = family === "shell" && progress !== RUNNING_A_COMMAND;
	// A code cell with no phase and no stated intent only has the generic
	// progress form, so it keeps every other precedence rule (including a
	// newer completed tool's intent) exactly as before.
	const preferProgress = family === "code" && runCodeHasProgressSignal(item, intent);
	return {
		text: namesCommand ? progress : (intent ?? progress),
		startedAt: parseTimestampMs(item.startedAt),
		waitsOnSubagents: WAITING_TOOLS.has(item.toolName ?? ""),
		preferProgress,
	};
}

// The phase a live code cell entered rides its raw code_call evidence; the
// shared progress form already reads it, but a bare "Running code" says
// nothing a completed step's intent does not say better.
function runCodeHasProgressSignal(item: ItemModel, intent: string | undefined): boolean {
	return intent !== undefined || codeCallEvidence(item)?.phases.at(-1)?.phase !== undefined;
}

// Characters over four, as the web's thinking estimate does (ThinkBlock.tsx):
// a count, never the thought itself. This runs on every render while the
// agent thinks, so it reads lengths through pendingTextJoined, which answers
// a streaming chunk view in O(1) instead of walking every chunk.
function thinkingTokens(item: ItemModel): number {
	const summaries = (item.reasoningSummaries ?? []).reduce(
		(total, chunks) => total + pendingTextJoined(chunks).length,
		0,
	);
	const text = item.text.length + (item.pendingText ? pendingTextJoined(item.pendingText).length : 0);
	return Math.round(Math.max(summaries, text) / 4);
}

function runningSubagents(session: TraySource): number {
	return runningSubagentCount(session.delegates ?? []);
}

/** The frames this phone saw each minute while the session was open: the
 * tray's meter (spec 16.4). A frame is a change to lastFrameAt. Minutes
 * before the screen opened read as empty, which is S5's fallback until the
 * hub reports activity buckets. */
export class FrameCounter {
	private counts = new Map<number, number>();

	record(at: number): void {
		const minute = Math.floor(at / 60_000);
		this.counts.set(minute, (this.counts.get(minute) ?? 0) + 1);
		for (const key of this.counts.keys()) if (key <= minute - PULSE_BARS) this.counts.delete(key);
	}

	hasFrames(): boolean {
		return this.counts.size > 0;
	}

	perMinute(now: number): number[] {
		const current = Math.floor(now / 60_000);
		return Array.from({ length: PULSE_BARS }, (_, index) => this.counts.get(current - (PULSE_BARS - 1 - index)) ?? 0);
	}
}
