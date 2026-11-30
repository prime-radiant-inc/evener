import { MAX_ATTACHMENTS } from "@evener/appwire-client";
import { expect, it } from "vitest";
import {
	completeShare,
	isShareFileRelPath,
	isShareFileName,
	pendingShares,
	parseSharePayload,
	type SharePort,
	type SharedFile,
	shareFileName,
	shareFilesDirRelPath,
} from "./sharePayload";

const HOUR = 60 * 60 * 1000;
const createdAt = "2026-10-18T20:00:00.000Z";

function payload(id: string, text: string, at = createdAt): { name: string; raw: string } {
	return {
		name: shareFileName(id),
		raw: JSON.stringify({ id, text, createdAt: at }),
	};
}

function sharedFile(id: string, name: string, overrides: Partial<SharedFile> = {}): SharedFile {
	return {
		relPath: `share-files/${id}/${name}`,
		name,
		mediaType: "image/jpeg",
		size: 1024,
		...overrides,
	};
}

function filePayload(id: string, files: unknown, text = ""): string {
	return JSON.stringify({ id, text, createdAt, files });
}

/** A directory of share files, addressed by file name. */
function fakePort(
	files: Record<string, string>,
	options: { failDir?: boolean } = {},
): SharePort & { events: string[]; removed: string[] } {
	const removed: string[] = [];
	const events: string[] = [];
	return {
		events,
		removed,
		async list() {
			return Object.keys(files).filter((name) => !removed.includes(name));
		},
		async read(name) {
			if (!(name in files)) throw new Error(`no such file: ${name}`);
			return files[name];
		},
		async remove(name) {
			events.push(`json:${name}`);
			removed.push(name);
			delete files[name];
		},
		async removeDir(relPath) {
			events.push(`dir:${relPath}`);
			if (options.failDir) throw new Error("directory is gone");
		},
	};
}

it("reads a payload whose file name matches its id", () => {
	const { name, raw } = payload("a1", "Ship it");
	const parsed = parseSharePayload(name, raw);
	expect(parsed).toEqual({ id: "a1", text: "Ship it", createdAt });
});

it("reads a file-only share", () => {
	const file = sharedFile("a1", "0-photo.jpg");
	const parsed = parseSharePayload(shareFileName("a1"), filePayload("a1", [file]));
	expect(parsed).toEqual({ id: "a1", text: "", createdAt, files: [file] });
});

it("reads a share with text and files", () => {
	const file = sharedFile("a1", "0-report.pdf", { mediaType: "application/pdf", size: 10 });
	const parsed = parseSharePayload(shareFileName("a1"), filePayload("a1", [file], "Here it is"));
	expect(parsed).toEqual({ id: "a1", text: "Here it is", createdAt, files: [file] });
});

it("allows whitespace text only when files came with it", () => {
	const file = sharedFile("a1", "0-photo.jpg");
	const parsed = parseSharePayload(shareFileName("a1"), filePayload("a1", [file], "  \n "));
	expect(parsed?.text).toBe("  \n ");
	expect(parsed?.files).toEqual([file]);
});

it("requires non-blank text when a share has no files", () => {
	const { name, raw } = payload("a1", "");
	expect(parseSharePayload(name, raw)).toBeNull();
	expect(parseSharePayload(shareFileName("a1"), filePayload("a1", [], "   "))).toBeNull();
	expect(parseSharePayload(shareFileName("a1"), filePayload("a1", undefined, "  "))).toBeNull();
});

it("drops an empty files list and keeps the text", () => {
	const parsed = parseSharePayload(shareFileName("a1"), filePayload("a1", [], "Only prose"));
	expect(parsed).toEqual({ id: "a1", text: "Only prose", createdAt });
});

it("refuses a payload whose id and file name disagree", () => {
	const { raw } = payload("a1", "Ship it");
	expect(shareFileName("a1")).toBe("share-a1.json");
	expect(parseSharePayload("share-other.json", raw)).toBeNull();
});

it("refuses an id that could escape its share directory", () => {
	for (const id of ["../evil", "a/b", "a\\b"]) {
		const raw = JSON.stringify({ id, text: "x", createdAt });
		expect(parseSharePayload(shareFileName(id), raw)).toBeNull();
	}
});

it("refuses a file that is not a payload at all", () => {
	expect(parseSharePayload("share-a1.json", "not json")).toBeNull();
	expect(parseSharePayload("share-a1.json", JSON.stringify({ id: "a1", text: "   ", createdAt: "x" }))).toBeNull();
	expect(parseSharePayload("share-a1.json", JSON.stringify({ id: "a1", text: "x", createdAt: 12 }))).toBeNull();
	expect(
		parseSharePayload("share-a1.json", JSON.stringify({ id: "a1", text: "x", createdAt, files: null })),
	).toBeNull();
	expect(
		parseSharePayload("share-a1.json", JSON.stringify({ id: "a1", text: "x", createdAt, files: "nope" })),
	).toBeNull();
});

it("refuses more files than the composer accepts", () => {
	const files = Array.from({ length: MAX_ATTACHMENTS + 1 }, (_, index) => sharedFile("a1", `${index}.jpg`));
	expect(parseSharePayload(shareFileName("a1"), filePayload("a1", files))).toBeNull();
});

it.each([
	["a nested subdirectory", sharedFile("a1", "sub/0-photo.jpg")],
	["a different share id", { ...sharedFile("a1", "0-photo.jpg"), relPath: "share-files/a2/0-photo.jpg" }],
	["a parent-directory escape", { ...sharedFile("a1", "0-photo.jpg"), relPath: "share-files/a1/../0-photo.jpg" }],
	["a backslash in the name", { ...sharedFile("a1", "0-photo.jpg"), relPath: "share-files/a1/0\\photo.jpg" }],
	["an empty file name", { ...sharedFile("a1", "0-photo.jpg"), name: "" }],
	["an empty media type", { ...sharedFile("a1", "0-photo.jpg"), mediaType: "" }],
	["a negative size", { ...sharedFile("a1", "0-photo.jpg"), size: -1 }],
	["a fractional size", { ...sharedFile("a1", "0-photo.jpg"), size: 1.5 }],
	["a non-object entry", "not a file"],
])("refuses a file with %s", (_label, file) => {
	expect(parseSharePayload(shareFileName("a1"), filePayload("a1", [file], "see attached"))).toBeNull();
});

it("confines a file path to its own share directory", () => {
	expect(isShareFileRelPath("a1", "share-files/a1/0-photo.jpg")).toBe(true);
	expect(isShareFileRelPath("a1", shareFilesDirRelPath("a1"))).toBe(false);
	expect(isShareFileRelPath("a1", "share-files/a1/")).toBe(false);
	expect(isShareFileRelPath("a1", "share-files/a1/a/b.jpg")).toBe(false);
	expect(isShareFileRelPath("a1", "share-files/a1/../x.jpg")).toBe(false);
	expect(isShareFileRelPath("a1", "share-files/a2/x.jpg")).toBe(false);
	expect(isShareFileRelPath("a1", "other/a1/x.jpg")).toBe(false);
	expect(isShareFileRelPath("a1", "share-files/a1/x\\y.jpg")).toBe(false);
	expect(isShareFileRelPath("a1", "share-files/a1/x\0.jpg")).toBe(false);
	expect(isShareFileRelPath("a/1", "share-files/a/1/x.jpg")).toBe(false);
	expect(isShareFileRelPath("a..", "share-files/a../x.jpg")).toBe(false);
});

it("accepts single-segment file names that contain consecutive dots", () => {
	expect(isShareFileRelPath("a1", "share-files/a1/0-notes..txt")).toBe(true);
	expect(isShareFileRelPath("a1", "share-files/a1/0-report...pdf")).toBe(true);
	const notes = sharedFile("a1", "0-notes..txt", { mediaType: "text/plain" });
	const report = sharedFile("a1", "0-report...pdf", { mediaType: "application/pdf", size: 10 });
	expect(parseSharePayload(shareFileName("a1"), filePayload("a1", [notes, report], "see attached"))).toEqual({
		id: "a1",
		text: "see attached",
		createdAt,
		files: [notes, report],
	});
});

it("still refuses a dot segment, a nested path, a separator, or a NUL in a file name", () => {
	for (const relPath of [
		"share-files/a1/..",
		"share-files/a1/.",
		"share-files/../x.txt",
		"share-files/a1/sub/x.txt",
		"share-files/a1/x\\y.txt",
		"share-files/a1/x\0.txt",
	]) {
		expect(isShareFileRelPath("a1", relPath)).toBe(false);
		const file = sharedFile("a1", "0-photo.jpg", { relPath });
		expect(parseSharePayload(shareFileName("a1"), filePayload("a1", [file], "see attached"))).toBeNull();
	}
});

it("still recognises the share's JSON file name", () => {
	expect(isShareFileName(shareFileName("a1"))).toBe(true);
	expect(isShareFileName("notes.txt")).toBe(false);
});

it("returns pending shares oldest first, skipping files it cannot read", async () => {
	const older = payload("old", "Older", new Date(2 * HOUR).toISOString());
	const newer = payload("new", "Newer", new Date(3 * HOUR).toISOString());
	const port = fakePort({ [newer.name]: newer.raw, [older.name]: older.raw, "share-broken.json": "{}" });
	const shares = await pendingShares(port);
	expect(shares.map((share) => share.id)).toEqual(["old", "new"]);
	expect(port.events).toEqual([]);
});

it("returns an empty list when nothing was shared", async () => {
	expect(await pendingShares(fakePort({}))).toEqual([]);
});

it("removes the share JSON before its files directory", async () => {
	const one = payload("one", "One", new Date(1).toISOString());
	const two = payload("two", "Two", new Date(2).toISOString());
	const port = fakePort({ [one.name]: one.raw, [two.name]: two.raw });
	await completeShare(port, "one");
	expect(port.events).toEqual(["json:share-one.json", "dir:share-files/one"]);
	expect((await pendingShares(port)).map((share) => share.id)).toEqual(["two"]);
});

it("completes a share even when its files directory cannot be removed", async () => {
	const one = payload("one", "One", new Date(1).toISOString());
	const port = fakePort({ [one.name]: one.raw }, { failDir: true });
	await expect(completeShare(port, "one")).resolves.toBeUndefined();
	expect(port.events).toEqual(["json:share-one.json", "dir:share-files/one"]);
});

it("completes a share when the port cannot remove directories", async () => {
	const one = payload("one", "One", new Date(1).toISOString());
	const port = fakePort({ [one.name]: one.raw });
	const withoutDir: SharePort = {
		list: port.list,
		read: port.read,
		remove: port.remove,
	};
	await expect(completeShare(withoutDir, "one")).resolves.toBeUndefined();
	expect(port.events).toEqual(["json:share-one.json"]);
});
