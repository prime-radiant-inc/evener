// A share that carries files crosses two native boundaries before the web
// composer sees it: HEIC photos have to become something every hub can upload,
// and base64 has to cross the WebKit bridge in pieces a single postMessage can
// carry. This module owns both rules so the view only sequences frames.
import type { SharedFile, SharePort } from "../share/sharePayload";

/** Base64 characters per bridge message. A 2 MiB string stays well under the
 * bridge's per-message ceiling while keeping each frame's JSON small. */
export const SHARE_FILE_CHUNK_CHARS = 2 * 1024 * 1024;

/** Encodes a shared photo the same way the composer encodes a picked image.
 * Injected in unit tests; production lazily loads the native picker. */
export type HeicEncoder = (image: {
	uri: string;
	name: string;
	type: string;
	size: number;
}) => Promise<{ data: string; mediaType: "image/jpeg" | "image/png" }>;

/** One file as the web composer receives it: a name, the media type the
 * encoded bytes actually are, and base64 for those bytes. */
export interface PreparedSharedFile {
	name: string;
	mediaType: string;
	data: string;
}

/** Whether a declared media type is HEIC or HEIF, which the web composer
 * cannot render as an image. */
export function isHeicMediaType(mediaType: string): boolean {
	const normalized = mediaType.trim().toLowerCase();
	return normalized === "image/heic" || normalized === "image/heif";
}

/** A converted photo keeps a name that matches its new bytes: a `.heic` or
 * `.heif` extension becomes `.jpg` or `.png`, other names stay as shared. */
export function renameForEncodedMediaType(name: string, mediaType: "image/jpeg" | "image/png"): string {
	const extension = mediaType === "image/png" ? ".png" : ".jpg";
	return name.replace(/\.(heic|heif)$/i, extension);
}

/** Base64 split into bridge-sized pieces. A 0-byte file is one empty chunk so
 * the web side still sees a complete file with `chunkCount === 1`. */
export function chunkBase64(data: string, chunkSize = SHARE_FILE_CHUNK_CHARS): string[] {
	if (data.length === 0) return [""];
	const chunks: string[] = [];
	for (let offset = 0; offset < data.length; offset += chunkSize) {
		chunks.push(data.slice(offset, offset + chunkSize));
	}
	return chunks;
}

/** Production encoder: the picker's own resize-and-JPEG path, loaded only when
 * a HEIC share actually arrives. */
async function encodeWithNativePicker(image: {
	uri: string;
	name: string;
	type: string;
	size: number;
}): Promise<{ data: string; mediaType: "image/jpeg" | "image/png" }> {
	const { nativeImagePicker } = await import("../nativeImagePicker");
	return nativeImagePicker.encode(image);
}

/** Reads one shared file the composer can attach. A HEIC or HEIF photo is
 * encoded to JPEG/PNG and renamed to match. Anything else, including a photo
 * the encoder cannot decode, falls back to its original bytes so the composer
 * can attach it as a file or report its standard rejection. */
export async function prepareSharedFile(
	file: SharedFile,
	port: Pick<SharePort, "readFileBase64" | "fileUri">,
	encodeHeic?: HeicEncoder,
): Promise<PreparedSharedFile> {
	if (isHeicMediaType(file.mediaType)) {
		const uri = port.fileUri?.(file.relPath) ?? null;
		if (uri) {
			const encode = encodeHeic ?? encodeWithNativePicker;
			try {
				const encoded = await encode({ uri, name: file.name, type: file.mediaType, size: file.size });
				return {
					name: renameForEncodedMediaType(file.name, encoded.mediaType),
					mediaType: encoded.mediaType,
					data: encoded.data,
				};
			} catch {
				// A corrupt or oversized photo still travels as its raw bytes.
			}
		}
	}
	if (!port.readFileBase64) throw new Error("Share file reader is unavailable.");
	const data = await port.readFileBase64(file.relPath);
	return { name: file.name, mediaType: file.mediaType, data };
}
