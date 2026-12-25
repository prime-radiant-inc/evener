// Takes away the notice of a request the phone could not keep, once it could.
import { MutationNotKeptError } from "./conversation/state/conversationMutation";
import { getNativeMutationRuntime } from "./nativeMutationRuntime";
import { useStorageRetry } from "./useStorageRetry";

const sharedOutboxAcceptsWrites = () => getNativeMutationRuntime().acceptsWrites();

/** While `failure` says the phone could not keep a request, asks after the
 * drafts' pauses whether storage accepts writes again, and calls `clear` when
 * it does. The request is not made again: that is the person's to do. */
export function usePhoneStorageNotice(
	failure: unknown,
	owner: unknown,
	clear: () => void,
	acceptsWrites: () => boolean = sharedOutboxAcceptsWrites,
): void {
	useStorageRetry(failure instanceof MutationNotKeptError ? "refused" : "working", owner, () => {
		let accepts = false;
		try {
			accepts = acceptsWrites();
		} catch {
			// The outbox still cannot be opened.
		}
		if (accepts) clear();
	});
}
