import { describe, expect, it } from "vitest";
import { removeSavedHub } from "./removeHub";
import type { PendingDeletedHubs } from "./pendingDeletedHubs";

const profile = { id: "hub", name: "Studio", origin: "http://localhost:9180" };

function memoryPending(initial: readonly string[] = []): PendingDeletedHubs & { readonly ids: string[] } {
	const ids = [...initial];
	return {
		ids,
		read: () => [...ids],
		add: (hubId) => {
			if (!ids.includes(hubId)) ids.push(hubId);
		},
		remove: (hubId) => {
			const at = ids.indexOf(hubId);
			if (at >= 0) ids.splice(at, 1);
		},
	};
}

describe("hub removal", () => {
	it("cleans a successfully removed hub even if reading the remaining list fails", async () => {
		let deleted = false;
		const result = await removeSavedHub(
			{
				remove: async () => {},
				list: async () => {
					throw new Error("read unavailable");
				},
			},
			{
				removeHub: () => {
					deleted = true;
				},
			},
			"hub",
		);
		expect(deleted).toBe(true);
		expect(result.removed).toBe(true);
		expect(result.profiles).toBeNull();
		expect(result.error).not.toBeNull();
	});

	it("cleans drafts after profile removal has completed", async () => {
		const events: string[] = [];
		const result = await removeSavedHub(
			{
				remove: async () => {
					await Promise.resolve();
					events.push("profile removed");
				},
				list: async () => [],
			},
			{
				removeHub: () => {
					events.push("drafts removed");
				},
			},
			"hub",
		);
		expect(events).toEqual(["profile removed", "drafts removed"]);
		expect(result).toEqual({ profiles: [], removed: true, error: null });
	});
	it("preserves drafts when the hub could not be removed", async () => {
		let deleted = false;
		const result = await removeSavedHub(
			{
				remove: async () => {
					throw new Error("storage unavailable");
				},
				list: async () => [profile],
			},
			{
				removeHub: () => {
					deleted = true;
				},
			},
			"hub",
		);
		expect(deleted).toBe(false);
		expect(result.profiles).toEqual([profile]);
		expect(result.error).not.toBeNull();
	});
	it("cleans drafts after partial credential removal and returns the actual remaining hubs", async () => {
		let deleted = false;
		const result = await removeSavedHub(
			{
				remove: async () => {
					throw new Error("index removed but credential delete failed");
				},
				list: async () => [],
			},
			{
				removeHub: () => {
					deleted = true;
				},
			},
			"hub",
		);
		expect(deleted).toBe(true);
		expect(result.profiles).toEqual([]);
		expect(result.error).not.toBeNull();
	});
	it("reports draft cleanup failure without putting a removed hub back in the list", async () => {
		const result = await removeSavedHub(
			{ remove: async () => {}, list: async () => [] },
			{
				removeHub: async () => {
					throw new Error("disk unavailable");
				},
			},
			"hub",
		);
		expect(result.profiles).toEqual([]);
		expect(result.error).not.toBeNull();
	});

	it("records the pending id before removing the profile and clears it after cleanup", async () => {
		const events: string[] = [];
		const pending = memoryPending();
		const result = await removeSavedHub(
			{
				remove: async () => {
					events.push(`remove:${pending.ids.join(",")}`);
				},
				list: async () => [],
			},
			{
				removeHub: async () => {
					events.push(`cleanup:${pending.ids.join(",")}`);
				},
			},
			"hub",
			{
				...pending,
				add: (hubId) => {
					pending.add(hubId);
					events.push(`pending:${hubId}`);
				},
				remove: (hubId) => {
					pending.remove(hubId);
					events.push(`cleared:${hubId}`);
				},
			},
		);
		expect(events).toEqual(["pending:hub", "remove:hub", "cleanup:hub", "cleared:hub"]);
		expect(pending.ids).toEqual([]);
		expect(result).toEqual({ profiles: [], removed: true, error: null });
	});

	it("rolls the pending id back when the profile was never removed", async () => {
		const pending = memoryPending();
		const result = await removeSavedHub(
			{
				remove: async () => {
					throw new Error("storage unavailable");
				},
				list: async () => [profile],
			},
			{ removeHub: () => {} },
			"hub",
			pending,
		);
		expect(pending.ids).toEqual([]);
		expect(result.removed).toBe(false);
	});

	it("keeps the pending id when neither the removal nor the list can be read", async () => {
		const pending = memoryPending();
		await removeSavedHub(
			{
				remove: async () => {
					throw new Error("storage unavailable");
				},
				list: async () => {
					throw new Error("read unavailable");
				},
			},
			{ removeHub: () => {} },
			"hub",
			pending,
		);
		expect(pending.ids).toEqual(["hub"]);
	});

	it("keeps the pending id when local cleanup fails so a launch can retry it", async () => {
		const pending = memoryPending();
		const result = await removeSavedHub(
			{ remove: async () => {}, list: async () => [] },
			{
				removeHub: async () => {
					throw new Error("disk busy");
				},
			},
			"hub",
			pending,
		);
		expect(pending.ids).toEqual(["hub"]);
		expect(result.removed).toBe(true);
		expect(result.error).not.toBeNull();
	});

	it("keeps the pending id when removal landed but the list read failed, then clears it", async () => {
		const pending = memoryPending();
		const result = await removeSavedHub(
			{
				remove: async () => {},
				list: async () => {
					throw new Error("read unavailable");
				},
			},
			{ removeHub: () => {} },
			"hub",
			pending,
		);
		expect(pending.ids).toEqual([]);
		expect(result.removed).toBe(true);
	});
});
