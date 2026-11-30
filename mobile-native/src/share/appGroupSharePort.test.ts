import { expect, it, vi } from "vitest";
import { appGroupSharePort, SHARE_APP_GROUP, type ShareGroupDirectory } from "./appGroupSharePort";

// expo-file-system re-exports through react-native's Flow sources, which
// vitest cannot parse; every suite that reaches it mocks it.
vi.mock("expo-file-system", () => ({
	Paths: { appleSharedContainers: {} },
	File: class {},
	Directory: class {},
}));

function file(name: string, text: string) {
	return {
		name,
		text: async () => text,
		textSync: () => text,
		delete: vi.fn(),
		exists: true,
	};
}

function binaryFile(name: string, base64: string, uri: string) {
	return { ...file(name, ""), base64: async () => base64, uri };
}

/** A fake App Group directory that records deletions and nested lookups. */
function fakeGroup(
	entries: Array<ReturnType<typeof file>>,
	extras: {
		nestedFiles?: Record<string, ReturnType<typeof file>>;
		nestedDirs?: Record<string, { exists: boolean; delete: ReturnType<typeof vi.fn> }>;
	} = {},
) {
	const listed = entries.map((entry) => ({ ...entry, name: entry.name }));
	const nestedFile = vi.fn((segments: string[]) => extras.nestedFiles?.[segments.join("/")] ?? null);
	const nestedDir = vi.fn((segments: string[]) => extras.nestedDirs?.[segments.join("/")] ?? null);
	return {
		listed,
		nestedFile,
		nestedDir,
		directory: {
			exists: true,
			list: vi.fn(() => listed),
			file: (name: string) => listed.find((entry) => entry.name === name) ?? null,
			nestedFile,
			nestedDir,
		} as unknown as ShareGroupDirectory,
	};
}

it("lists only share files from the app group directory", async () => {
	const share = file("share-a.json", "{}");
	const other = file("notes.txt", "hi");
	const { directory } = fakeGroup([share, other]);
	const port = appGroupSharePort(() => directory);
	expect(await port.list()).toEqual(["share-a.json"]);
});

it("reads a share's text from the directory", async () => {
	const share = file("share-a.json", '{"id":"a"}');
	const { directory } = fakeGroup([share]);
	const port = appGroupSharePort(() => directory);
	expect(await port.read("share-a.json")).toBe('{"id":"a"}');
	// The read resolves its file without enumerating the directory again.
	expect(directory.list).toHaveBeenCalledTimes(0);
});

it("removes only the file it names", async () => {
	const share = file("share-a.json", "{}");
	const other = file("share-b.json", "{}");
	const { directory } = fakeGroup([share, other]);
	const port = appGroupSharePort(() => directory);
	await port.remove("share-a.json");
	expect(share.delete).toHaveBeenCalledTimes(1);
	expect(other.delete).not.toHaveBeenCalled();
});

it("reports no files when the app group container is absent", async () => {
	const port = appGroupSharePort(() => null);
	expect(await port.list()).toEqual([]);
	await expect(port.remove("share-a.json")).resolves.toBeUndefined();
	expect(port.fileUri?.("share-files/a/0-photo.jpg")).toBeNull();
	await expect(port.removeDir?.("share-files/a")).resolves.toBeUndefined();
	await expect(port.readFileBase64?.("share-files/a/0-photo.jpg")).rejects.toThrow();
});

it("refuses a container that does not exist", async () => {
	const port = appGroupSharePort(() => ({ exists: false, list: () => [] }) as unknown as ShareGroupDirectory);
	expect(await port.list()).toEqual([]);
	expect(port.fileUri?.("share-files/a/0-photo.jpg")).toBeNull();
	await expect(port.readFileBase64?.("share-files/a/0-photo.jpg")).rejects.toThrow();
});

it("reads one shared file as base64 without listing the directory", async () => {
	const entry = binaryFile("0-photo.jpg", "aGk=", "file:///app-group/share-files/a/0-photo.jpg");
	const group = fakeGroup([], { nestedFiles: { "share-files/a/0-photo.jpg": entry } });
	const port = appGroupSharePort(() => group.directory);
	const read = port.readFileBase64;
	expect(read).toBeDefined();
	await expect(read?.("share-files/a/0-photo.jpg")).resolves.toBe("aGk=");
	expect(group.nestedFile).toHaveBeenCalledWith(["share-files", "a", "0-photo.jpg"]);
	expect(group.directory.list).toHaveBeenCalledTimes(0);
});

it("reports a shared file's URI", () => {
	const entry = binaryFile("0-photo.jpg", "aGk=", "file:///app-group/share-files/a/0-photo.jpg");
	const group = fakeGroup([], { nestedFiles: { "share-files/a/0-photo.jpg": entry } });
	const port = appGroupSharePort(() => group.directory);
	expect(port.fileUri?.("share-files/a/0-photo.jpg")).toBe("file:///app-group/share-files/a/0-photo.jpg");
	expect(port.fileUri?.("share-files/a/missing.jpg")).toBeNull();
});

it("removes a share's files directory", async () => {
	const dir = { exists: true, delete: vi.fn() };
	const group = fakeGroup([], { nestedDirs: { "share-files/a": dir } });
	const port = appGroupSharePort(() => group.directory);
	await port.removeDir?.("share-files/a");
	expect(group.nestedDir).toHaveBeenCalledWith(["share-files", "a"]);
	expect(dir.delete).toHaveBeenCalledTimes(1);
});

it("resolves when a share's files directory is already gone", async () => {
	const group = fakeGroup([]);
	const port = appGroupSharePort(() => group.directory);
	await expect(port.removeDir?.("share-files/a")).resolves.toBeUndefined();
});

it("refuses a relative path that could escape share-files", async () => {
	const entry = binaryFile("secret", "c2VjcmV0", "file:///secret");
	const dir = { exists: true, delete: vi.fn() };
	const group = fakeGroup([], {
		nestedFiles: { "share-files/../../secret": entry },
		nestedDirs: { "share-files/../../secret": dir },
	});
	const port = appGroupSharePort(() => group.directory);
	const read = port.readFileBase64;
	for (const bad of [
		"share-files/../../secret",
		"share-files/a/../secret",
		"share-files/./secret",
		"share-files//secret",
		"share-files",
		"other/a/secret",
		"share-files/a/secret\\x",
		"share-files/a/secret\0x",
	]) {
		await expect(read?.(bad)).rejects.toThrow();
		expect(port.fileUri?.(bad)).toBeNull();
		await port.removeDir?.(bad);
	}
	expect(group.nestedFile).not.toHaveBeenCalled();
	expect(group.nestedDir).not.toHaveBeenCalled();
	expect(dir.delete).not.toHaveBeenCalled();
});

it("refuses a nested file the container reports without base64 content", async () => {
	const entry = file("0-photo.jpg", "");
	const group = fakeGroup([], { nestedFiles: { "share-files/a/0-photo.jpg": entry } });
	const port = appGroupSharePort(() => group.directory);
	await expect(port.readFileBase64?.("share-files/a/0-photo.jpg")).rejects.toThrow();
});

it("names the app group the extension writes to", () => {
	expect(SHARE_APP_GROUP).toBe("group.com.primeradiant.evener.native");
});
