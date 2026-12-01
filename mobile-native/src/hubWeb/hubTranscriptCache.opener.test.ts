// The production opener is the only path that finds the native transcript
// cache directory and hands it to expo-sqlite. Mocking the native module and
// expo-sqlite here pins the directory argument and the refusal when the
// native method is missing, which the injected-open store tests cannot reach.
import { describe, expect, it, vi } from "vitest";
import { HubTranscriptCache, type AsyncSQLiteDatabase } from "./hubTranscriptCache";

const harness = vi.hoisted(() => ({
	directory: undefined as string | undefined,
	openDatabaseAsync: vi.fn(),
}));

vi.mock("react-native-webview/lib/NativeRNCWebViewModule", () => ({
	default: {
		get transcriptCacheDirectory() {
			if (harness.directory === undefined) return undefined;
			return async () => harness.directory;
		},
	},
}));
vi.mock("expo-sqlite", () => ({ openDatabaseAsync: harness.openDatabaseAsync }));

const adapter: AsyncSQLiteDatabase = {
	async execAsync() {},
	async getAllAsync<T>(): Promise<T[]> {
		return [];
	},
	async getFirstAsync<T>(): Promise<T | null> {
		return null;
	},
	async runAsync() {},
	async withExclusiveTransactionAsync(task) {
		await task(adapter);
	},
	async closeAsync() {},
};

function configure(directory: string | undefined): void {
	harness.directory = directory;
	harness.openDatabaseAsync.mockReset();
	harness.openDatabaseAsync.mockResolvedValue(adapter);
}

describe("HubTranscriptCache production opener", () => {
	it("opens the database in the directory the native module returns", async () => {
		const directory = "/var/mobile/Containers/Data/Application/abc/Library/Application Support/EvenerTranscriptCache";
		configure(directory);
		const cache = new HubTranscriptCache();
		expect(await cache.count("hub")).toEqual({ count: 0 });
		expect(harness.openDatabaseAsync).toHaveBeenCalledWith("evener-transcript-cache.db", {}, directory);
		await cache.close();
	});

	it("leaves the cache unavailable when the native directory method is missing", async () => {
		configure(undefined);
		const cache = new HubTranscriptCache();
		expect(await cache.count("hub")).toEqual({ count: null });
		expect(harness.openDatabaseAsync).not.toHaveBeenCalled();
		await cache.close();
	});
});
