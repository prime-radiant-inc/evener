// Hub removal is not atomic across SecureStore and the iPhone's caches. The
// removal records the hub id here before it deletes the saved profile, then
// clears the record once the hub's WebKit and SQLite data is gone. A launch
// sweep finishes any removal a crash or a stalled database left behind, and it
// only ever touches ids that are absent from the saved profile list.
import { Storage } from "expo-sqlite/kv-store";
import type { SyncStringStorage } from "./syncStringStorage";

export const PENDING_DELETED_HUBS_KEY = "evener.native.pending-deleted-hubs";

export interface PendingDeletedHubs {
	read(): string[];
	add(hubId: string): void;
	remove(hubId: string): void;
}

function readIds(storage: SyncStringStorage): string[] {
	try {
		const value: unknown = JSON.parse(storage.getItemSync(PENDING_DELETED_HUBS_KEY) ?? "[]");
		if (!Array.isArray(value)) return [];
		return [...new Set(value.filter((id): id is string => typeof id === "string" && id.length > 0))];
	} catch {
		return [];
	}
}

function writeIds(storage: SyncStringStorage, ids: readonly string[]): void {
	try {
		if (ids.length > 0) storage.setItemSync(PENDING_DELETED_HUBS_KEY, JSON.stringify(ids));
		else storage.removeItemSync(PENDING_DELETED_HUBS_KEY);
	} catch {
		// Failing to record the id must not block the removal itself. At worst a
		// local cleanup that timed out has to wait for another removal or for the
		// app to be reinstalled.
	}
}

export function createPendingDeletedHubs(storage: SyncStringStorage): PendingDeletedHubs {
	return {
		read: () => readIds(storage),
		add(hubId: string): void {
			const ids = readIds(storage);
			if (!ids.includes(hubId)) writeIds(storage, [...ids, hubId]);
		},
		remove(hubId: string): void {
			writeIds(
				storage,
				readIds(storage).filter((id) => id !== hubId),
			);
		},
	};
}

/**
 * Finishes removals left pending. An id that is still saved means the removal
 * never happened, so its record is dropped and its data is left alone. An id
 * absent from the saved list is an orphan: its WebKit and SQLite data is
 * deleted, and the record is dropped only once that cleanup finishes so a
 * failure keeps retrying on later launches.
 */
export async function sweepPendingDeletedHubs(
	pending: PendingDeletedHubs,
	savedHubIds: readonly string[],
	removeHubData: (hubId: string) => Promise<void>,
): Promise<void> {
	const saved = new Set(savedHubIds);
	for (const hubId of pending.read()) {
		if (saved.has(hubId)) {
			pending.remove(hubId);
			continue;
		}
		try {
			await removeHubData(hubId);
			pending.remove(hubId);
		} catch {
			// Keep it pending for the next launch; the hub is already gone, so
			// retrying only deletes a derived cache again.
		}
	}
}

/** The device's own pending set, shared by removal and the launch sweep. */
export const devicePendingDeletedHubs = createPendingDeletedHubs(Storage);
