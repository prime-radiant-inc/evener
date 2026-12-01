import { describe, expect, it } from "vitest";
import { createPendingDeletedHubs, PENDING_DELETED_HUBS_KEY, sweepPendingDeletedHubs } from "./pendingDeletedHubs";
import type { SyncStringStorage } from "./syncStringStorage";

function memoryStorage(
	initial: Record<string, string> = {},
): SyncStringStorage & { readonly values: Map<string, string> } {
	const values = new Map(Object.entries(initial));
	return {
		values,
		getItemSync: (key) => values.get(key) ?? null,
		setItemSync: (key, value) => void values.set(key, value),
		removeItemSync: (key) => void values.delete(key),
	};
}

describe("pending deleted hubs", () => {
	it("records ids as a JSON string array and removes the key when empty", () => {
		const storage = memoryStorage();
		const pending = createPendingDeletedHubs(storage);
		pending.add("hub-a");
		pending.add("hub-b");
		pending.add("hub-a");
		expect(JSON.parse(storage.values.get(PENDING_DELETED_HUBS_KEY) ?? "null")).toEqual(["hub-a", "hub-b"]);
		expect(pending.read()).toEqual(["hub-a", "hub-b"]);
		pending.remove("hub-a");
		expect(pending.read()).toEqual(["hub-b"]);
		pending.remove("hub-b");
		expect(pending.read()).toEqual([]);
		expect(storage.values.has(PENDING_DELETED_HUBS_KEY)).toBe(false);
	});

	it("reads damaged or foreign values as no pending ids", () => {
		for (const value of ["not json", "{}", JSON.stringify([1, null, "ok", ""]), JSON.stringify([{ id: "hub" }])]) {
			const storage = memoryStorage({ [PENDING_DELETED_HUBS_KEY]: value });
			expect(createPendingDeletedHubs(storage).read()).toEqual(
				value === JSON.stringify([1, null, "ok", ""]) ? ["ok"] : [],
			);
		}
	});

	it("deletes orphaned ids and clears them, without touching saved hubs", async () => {
		const storage = memoryStorage({ [PENDING_DELETED_HUBS_KEY]: JSON.stringify(["gone", "saved"]) });
		const pending = createPendingDeletedHubs(storage);
		const cleared: string[] = [];
		await sweepPendingDeletedHubs(pending, ["saved"], async (hubId) => {
			cleared.push(hubId);
		});
		expect(cleared).toEqual(["gone"]);
		expect(pending.read()).toEqual([]);
	});

	it("keeps an id whose cleanup failed so the next launch retries it", async () => {
		const pending = createPendingDeletedHubs(
			memoryStorage({ [PENDING_DELETED_HUBS_KEY]: JSON.stringify(["stuck", "gone"]) }),
		);
		const cleared: string[] = [];
		await sweepPendingDeletedHubs(pending, [], async (hubId) => {
			if (hubId === "stuck") throw new Error("disk busy");
			cleared.push(hubId);
		});
		expect(cleared).toEqual(["gone"]);
		expect(pending.read()).toEqual(["stuck"]);
	});
});
