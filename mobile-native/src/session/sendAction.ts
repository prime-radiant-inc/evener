// The native adapter supplies the shared send/queue gate with pending sends,
// connection state, and the recovery action allowed by the session owner.
import {
	NATIVE_SEND_QUEUE_POLICY,
	sendQueueGate,
	type SendQueueRecovery,
	type ThreadModel,
} from "@evener/appwire-client";
import { ownPendingSend, type PendingTurnEntry } from "@evener/appwire-client/state/mutation";

export type SendAction = "send" | "queue" | "resume" | "none";

export type SendSource = Pick<ThreadModel, "status" | "capabilities" | "resumeRequired" | "harness">;

export function needsHarnessReconnect(thread: Pick<SendSource, "harness" | "resumeRequired">): boolean {
	return thread.resumeRequired === true && !!thread.harness && thread.harness !== "evener";
}

export function nativeSendQueueRecovery(conversation: SendSource): SendQueueRecovery {
	if (needsHarnessReconnect(conversation)) return { kind: "blocked" };
	return conversation.resumeRequired ? { kind: "explicit-resume" } : { kind: "none" };
}

export function sendAction(
	conversation: SendSource,
	pendingMutations: readonly PendingTurnEntry[] | null | undefined,
	connected: boolean,
): SendAction {
	return sendQueueGate({
		statusType: conversation.status.type,
		capabilities: conversation.capabilities,
		hasPendingSend: ownPendingSend(pendingMutations),
		connected,
		recovery: nativeSendQueueRecovery(conversation),
		policy: NATIVE_SEND_QUEUE_POLICY,
	}).action;
}

export function composerPlaceholder(action: SendAction, questionPending: boolean): string {
	if (questionPending) return "Answer or ask…";
	if (action === "queue") return "Tell the agent something…";
	if (action === "resume") return "Message to resume";
	return "Message";
}

/** Send's accessibility label names the action and whether it will wait for a connection. */
export function sendLabel(action: SendAction, questionPending: boolean, connected = true): string {
	if (!connected) return questionPending ? "Send answer when you're back online" : "Send when you're back online";
	if (questionPending) return "Send answer";
	if (action === "queue") return "Queue message";
	if (action === "resume") return "Send and resume";
	return "Send";
}
