import { expect, it, vi } from "vitest";
import type { SharedFile } from "../share/sharePayload";
import { sharePort } from "../share/shareTestkit";
import {
	chunkBase64,
	isHeicMediaType,
	prepareSharedFile,
	renameForEncodedMediaType,
	SHARE_FILE_CHUNK_CHARS,
} from "./shareFilePrep";

function sharedFile(overrides: Partial<SharedFile> = {}): SharedFile {
	return {
		relPath: "share-files/s1/photo.heic",
		name: "photo.heic",
		mediaType: "image/heic",
		size: 4,
		...overrides,
	};
}

it("splits base64 into bridge-sized chunks that reconstruct exactly", () => {
	expect(chunkBase64("", 4)).toEqual([""]);
	expect(chunkBase64("abcd", 4)).toEqual(["abcd"]);
	expect(chunkBase64("abcdefghij", 4)).toEqual(["abcd", "efgh", "ij"]);
	const data = "x".repeat(SHARE_FILE_CHUNK_CHARS * 2 + 5);
	expect(chunkBase64(data)).toHaveLength(3);
	expect(chunkBase64(data).join("")).toBe(data);
});

it("recognizes HEIC and HEIF media types regardless of case or padding", () => {
	expect(isHeicMediaType("image/heic")).toBe(true);
	expect(isHeicMediaType(" Image/HEIF ")).toBe(true);
	expect(isHeicMediaType("image/jpeg")).toBe(false);
	expect(isHeicMediaType("")).toBe(false);
});

it("renames a HEIC or HEIF extension to match encoded bytes and leaves others alone", () => {
	expect(renameForEncodedMediaType("photo.HEIC", "image/jpeg")).toBe("photo.jpg");
	expect(renameForEncodedMediaType("photo.heif", "image/jpeg")).toBe("photo.jpg");
	expect(renameForEncodedMediaType("photo.heic", "image/png")).toBe("photo.png");
	expect(renameForEncodedMediaType("notes.txt", "image/jpeg")).toBe("notes.txt");
	expect(renameForEncodedMediaType("photo.heic.backup", "image/jpeg")).toBe("photo.heic.backup");
});

it("reads an ordinary shared file as its raw bytes", async () => {
	const file = sharedFile({ relPath: "share-files/s1/report.pdf", name: "report.pdf", mediaType: "application/pdf" });
	const port = sharePort([], { [file.relPath]: "JVBERi0=" });
	await expect(prepareSharedFile(file, port)).resolves.toEqual({
		name: "report.pdf",
		mediaType: "application/pdf",
		data: "JVBERi0=",
	});
});

it("encodes a HEIC photo to JPEG and renames it to match", async () => {
	const file = sharedFile();
	const port = sharePort([], { [file.relPath]: "aGVpYw==" });
	const encodeHeic = vi.fn(async () => ({ data: "anBlZw==", mediaType: "image/jpeg" as const }));
	await expect(prepareSharedFile(file, port, encodeHeic)).resolves.toEqual({
		name: "photo.jpg",
		mediaType: "image/jpeg",
		data: "anBlZw==",
	});
	expect(encodeHeic).toHaveBeenCalledWith({
		uri: `file:///app-group/${file.relPath}`,
		name: file.name,
		type: file.mediaType,
		size: file.size,
	});
});

it("falls back to a failed HEIC photo's raw bytes so the composer can reject it normally", async () => {
	const file = sharedFile();
	const port = sharePort([], { [file.relPath]: "aGVpYw==" });
	const encodeHeic = vi.fn(async () => {
		throw new Error("decode failed");
	});
	await expect(prepareSharedFile(file, port, encodeHeic)).resolves.toEqual({
		name: "photo.heic",
		mediaType: "image/heic",
		data: "aGVpYw==",
	});
});
