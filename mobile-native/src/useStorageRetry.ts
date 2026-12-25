// Repeats what the phone's storage refused, for state a component owns.
import { useEffect, useRef, useState } from "react";
import { reconnectDelay } from "./hubConnection";

/** `trying` is a try still under way: it neither ends the backoff nor starts
 * another try. */
export type StorageState = "working" | "refused" | "trying";

/** While storage refuses, calls `retry` after the drafts' backoff
 * (DraftDocument.followStorage): 1, 2, 4, 8 and 16 seconds, then every 30.
 * Storage never says that it works again. `retry` is the latest render's, so it
 * saves or reads what is current when it runs. Another `owner` starts the
 * backoff over; unmounting ends it. */
export function useStorageRetry(storage: StorageState, owner: unknown, retry: () => void): void {
	const [tries, setTries] = useState({ owner, count: 0 });
	const count = tries.owner === owner ? tries.count : 0;
	const latest = useRef(retry);
	useEffect(() => {
		latest.current = retry;
	});
	useEffect(() => {
		if (storage === "working" && count > 0) setTries({ owner, count: 0 });
		if (storage !== "refused") return;
		const timer = setTimeout(
			() => {
				setTries({ owner, count: count + 1 });
				latest.current();
			},
			reconnectDelay(count + 1),
		);
		return () => clearTimeout(timer);
	}, [storage, owner, count]);
}
