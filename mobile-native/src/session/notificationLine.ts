// What a delegate or job notification says in the transcript (spec 8.2, 9):
// one line naming who and what happened ("Fix race in tree settle finished"),
// at most two lines beneath (the report, the failure, the note), and what
// tapping it does: open the subagent, or show the job's output in place. Pure,
// so the copy rules live apart from how NotificationCards draws them.
import {
	type EvenerDelegateInfo,
	isNotificationRemnant,
	type NotificationOutcome,
	type ParsedNotification,
	statedIntentOf,
} from "@evener/appwire-client";
import { delegateTitle } from "./subagentLine";

/** What a notification says happened: its outcome, or "reported" when it
 * names none this client knows; a quiet subagent, an update, a watch that
 * fired, another session's message, or another notice. */
export type NotificationKind = NotificationOutcome | "reported" | "quiet" | "update" | "watch" | "message" | "notice";

export interface NotificationLine {
	kind: NotificationKind;
	headline: string;
	detail?: string;
	failed: boolean;
	/** The subagent tapping opens: its own transcript, its title, and its
	 * run's start when the roster names it, so its screen times the run as the
	 * card's session does (#2988). */
	subagent?: { ref: string; title: string; runStartedAt?: string };
	/** The session whose message this is, which tapping opens. */
	session?: { ref: string; title: string };
	/** A job's output, shown in place when tapped. */
	output?: string;
}

const VERBS: Record<NotificationOutcome, string> = {
	completed: "finished",
	failed: "failed",
	stopped: "stopped",
};

function said(subject: string, outcome: NotificationOutcome | undefined, fallback?: string): string {
	const verb = outcome ? VERBS[outcome] : fallback;
	return verb ? `${subject} ${verb}` : subject;
}

/** What a steer's text between notifications reads as: itself, or, for
 * notification markup that didn't parse, a neutral line in its place. */
export function notificationText(text: string): string {
	return isNotificationRemnant(text) ? "A notification couldn't be read" : text;
}

export function notificationLine(
	notification: ParsedNotification,
	delegates: readonly EvenerDelegateInfo[] | undefined,
): NotificationLine {
	const failed = notification.outcome === "failed";
	switch (notification.type) {
		case "delegate": {
			const subagent = delegates?.find((candidate) => candidate.delegateId === notification.delegateId);
			const subject = notification.name || delegateTitle(subagent) || statedIntentOf(notification) || "Subagent";
			const ref = subagent?.transcriptRef ?? notification.transcriptRef;
			const line: NotificationLine = notification.quiet
				? { kind: "quiet", headline: `${subject} quiet · ${notification.quiet.silence}`, failed }
				: notification.update
					? { kind: "update", headline: `${subject} sent an update`, failed }
					: // A report whose ending this client doesn't know still reported.
						{
							kind: notification.outcome ?? "reported",
							headline: said(subject, notification.outcome, "reported"),
							failed,
						};
			// The parser hands a report's message and retires the machinery stubs
			// and a failure whose whole error is its ending (the delegate redesign,
			// mockups 24-delegate-complete): a failed packet frame's cause rides as
			// its `ending` in words, so the line keeps saying it; a stopped run's
			// headline says the stop, and its ending names who or what stopped it
			// ("stopped by its coordinator") - the hub's static head shows the same
			// words. A legacy attribute-shaped frame keeps its whole report in
			// `excerpt` with a raw reason code in `reason`, so the excerpt reads
			// first and the code never wins - `reason` is never display prose for
			// legacy frames, so it never takes this seat at all.
			const detail =
				notification.message ??
				(notification.excerpt || undefined) ??
				(notification.outcome === "failed" || notification.outcome === "stopped" ? notification.ending : undefined);
			if (detail) line.detail = detail;
			if (ref)
				line.subagent = {
					ref,
					title: subject,
					// A finished run's start is no Working time; only a still-open
					// delegate's card carries it to the screen it opens (#2988).
					...(subagent !== undefined && subagent.terminal !== true && subagent.runStartedAt !== undefined
						? { runStartedAt: subagent.runStartedAt }
						: {}),
				};
			return line;
		}
		case "job": {
			const subject = notification.intent || notification.description || "Background job";
			const line: NotificationLine = {
				kind: notification.outcome ?? "reported",
				headline: said(subject, notification.outcome),
				failed,
			};
			if (failed) {
				// -1 is the daemon's signalled-not-exited sentinel, never an exit
				// status; the title already says the command was killed.
				const { exitCode } = notification;
				line.detail =
					exitCode === undefined || exitCode === -1 ? notification.title : `${notification.title} · exit ${exitCode}`;
			}
			// A delegate job's excerpt is its report's envelope; the parser has
			// already read the report out of it.
			const output = notification.message ?? notification.excerpt;
			if (output) line.output = output;
			return line;
		}
		case "watch": {
			// A watch's prose opens with the sentence its title already says
			// ("Timer fired after 300s."); what follows is the watch's own note.
			const note = (notification.prose ?? "").split("\n").slice(1).join("\n").trim();
			return { kind: "watch", headline: notification.title, failed, ...(note ? { detail: note } : {}) };
		}
		case "session": {
			const sender = notification.name || "Another session";
			return {
				kind: "message",
				headline: `From ${sender}`,
				failed,
				...(notification.message ? { detail: notification.message } : {}),
				...(notification.transcriptRef ? { session: { ref: notification.transcriptRef, title: sender } } : {}),
			};
		}
		default: {
			// A watch delivery's secondary, or a replayed observer callback's body.
			const detail = notification.secondary || notification.message || notification.excerpt;
			return { kind: "notice", headline: notification.title, failed, ...(detail ? { detail } : {}) };
		}
	}
}
