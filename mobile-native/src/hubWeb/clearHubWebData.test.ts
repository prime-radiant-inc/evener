import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

const harness = vi.hoisted(() => ({
	usesWorkspace: true,
	hasWebClear: true,
	events: [] as string[],
	webClear: vi.fn(async (_id: string) => {}),
	deleteHub: vi.fn(async (_id: string) => {}),
}));

vi.mock("../workspaceAvailability", () => ({ usesHubWorkspace: () => harness.usesWorkspace }));
vi.mock("react-native-webview/lib/NativeRNCWebViewModule", () => ({
	default: {
		get clearWebsiteDataStore() {
			if (!harness.hasWebClear) return undefined;
			return async (id: string) => {
				harness.events.push(`web:${id}`);
				await harness.webClear(id);
			};
		},
	},
}));
vi.mock("./hubTranscriptCache", () => ({
	sharedHubTranscriptCache: () => ({
		deleteHub: async (id: string) => {
			harness.events.push(`sqlite:${id}`);
			await harness.deleteHub(id);
		},
	}),
}));

import { CLEAR_HUB_SQLITE_WAIT_MS, clearHubWebData } from "./clearHubWebData";

beforeEach(() => {
	harness.usesWorkspace = true;
	harness.hasWebClear = true;
	harness.events = [];
	harness.webClear.mockReset();
	harness.webClear.mockResolvedValue(undefined);
	harness.deleteHub.mockReset();
	harness.deleteHub.mockResolvedValue(undefined);
});

afterEach(() => {
	vi.useRealTimers();
});

describe("clearHubWebData", () => {
	it("clears WebKit data and the SQLite cache for the hub", async () => {
		await clearHubWebData("hub-a");
		expect(harness.events).toEqual(["web:hub-a", "sqlite:hub-a"]);
	});

	it("runs the SQLite deletion after a WebKit failure", async () => {
		harness.webClear.mockRejectedValueOnce(new Error("WebKit unavailable"));
		await expect(clearHubWebData("hub-a")).rejects.toThrow("WebKit unavailable");
		expect(harness.events).toEqual(["web:hub-a", "sqlite:hub-a"]);
	});

	it("runs the SQLite deletion when the native WebKit method is missing", async () => {
		harness.hasWebClear = false;
		await expect(clearHubWebData("hub-a")).rejects.toThrow();
		expect(harness.events).toEqual(["sqlite:hub-a"]);
	});

	it("reports a SQLite deletion failure after clearing WebKit data", async () => {
		harness.deleteHub.mockRejectedValueOnce(new Error("database busy"));
		await expect(clearHubWebData("hub-a")).rejects.toThrow("database busy");
		expect(harness.events).toEqual(["web:hub-a", "sqlite:hub-a"]);
	});

	it("stops waiting for SQLite after the two-second bound", async () => {
		vi.useFakeTimers();
		harness.deleteHub.mockImplementationOnce(() => new Promise<void>(() => {}));
		const clearing = clearHubWebData("hub-a");
		const rejected = expect(clearing).rejects.toThrow();
		await vi.advanceTimersByTimeAsync(CLEAR_HUB_SQLITE_WAIT_MS);
		await rejected;
		expect(CLEAR_HUB_SQLITE_WAIT_MS).toBe(2_000);
		expect(harness.events).toEqual(["web:hub-a", "sqlite:hub-a"]);
	});

	it("does nothing away from the iPhone workspace", async () => {
		harness.usesWorkspace = false;
		await clearHubWebData("hub-a");
		expect(harness.events).toEqual([]);
	});
});
