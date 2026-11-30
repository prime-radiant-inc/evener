// Shares handed over by the iOS share extension (spec: share intent). The
// extension writes one JSON file per share into the App Group container and
// the app reads them back here. A file is deleted only once its content is
// safely in a draft, so a crash or a failed launch never loses the share.
import { MAX_ATTACHMENTS } from "@evener/appwire-client";

/** One file the extension copied beside a share. */
export interface SharedFile {
	/** The file's path inside the App Group, always under share-files/<id>/. */
	relPath: string;
	/** The display name the person shared. */
	name: string;
	/** The MIME type the extension resolved. */
	mediaType: string;
	/** Size in bytes. */
	size: number;
}

/** A share the extension wrote: the text, URL or files the person shared. */
export interface SharedPayload {
	/** The payload's identity, which is also the file name's. */
	id: string;
	/** What was shared, ready to merge into a composer draft. Empty when the
	 * share carried only files. */
	text: string;
	/** When the extension wrote it, as an ISO string. */
	createdAt: string;
	/** Files the extension copied, when the share carried any. */
	files?: SharedFile[];
}

export interface WorkspaceShare extends SharedPayload {
	hubId: string;
	path: string;
}

/** The App Group directory as this module needs it. Production is the app
 * group container; tests pass a directory of their own. */
export interface SharePort {
	list(): Promise<string[]>;
	read(name: string): Promise<string>;
	remove(name: string): Promise<void>;
	/** One shared file's bytes, base64-encoded. */
	readFileBase64?(relPath: string): Promise<string>;
	/** A URI a native file viewer can open, or null when the file is gone. */
	fileUri?(relPath: string): string | null;
	/** Removes every file a share copied. */
	removeDir?(relPath: string): Promise<void>;
}

/** The one file name a share's id reads from. The extension writes and the app
 * deletes by this same name, so neither has a second spelling to keep level. */
export function shareFileName(id: string): string {
	return `share-${id}.json`;
}

/** The directory one share's copied files live in, relative to the container. */
export function shareFilesDirRelPath(id: string): string {
	return `share-files/${id}`;
}

/** Whether a directory entry is a share file, by the one naming rule. */
export function isShareFileName(name: string): boolean {
	return name.startsWith("share-") && name.endsWith(".json");
}

/** Whether a single path segment carries a separator, a NUL, or is `.`/`..`. */
function isUnsafePathSegment(value: string): boolean {
	return (
		!value || value === "." || value === ".." || value.includes("/") || value.includes("\\") || value.includes("\0")
	);
}

/** Whether a share id could escape or nest its own file directory. Ids are
 * extension-minted names, so they keep the no-dot-dot rule that the segment
 * check alone would relax for legal file names. */
function isUnsafeShareId(value: string): boolean {
	return isUnsafePathSegment(value) || value.includes("..");
}

/** Whether `relPath` names exactly one file inside this share's own
 * `share-files/<id>/` directory. Anything that could reach another share, a
 * parent directory or a nested subdirectory is refused. */
export function isShareFileRelPath(id: string, relPath: string): boolean {
	if (!id.trim() || isUnsafeShareId(id)) return false;
	const prefix = `${shareFilesDirRelPath(id)}/`;
	if (!relPath.startsWith(prefix)) return false;
	return !isUnsafePathSegment(relPath.slice(prefix.length));
}

/** Confined segments for a share's files dir or one file in it, or null when the path could escape. */
export function confinedSharePathSegments(relPath: string, kind: "dir" | "file"): string[] | null {
	if (relPath.includes("\\") || relPath.includes("\0")) return null;
	const segments = relPath.split("/");
	if (segments[0] !== "share-files") return null;
	const id = segments[1] ?? "";
	if (kind === "dir") {
		if (segments.length !== 2 || !id.trim() || isUnsafeShareId(id)) return null;
		return segments;
	}
	if (segments.length !== 3 || !isShareFileRelPath(id, relPath)) return null;
	return segments;
}

/** Whether `value` is a file record the extension would have written. */
function isSharedFile(value: unknown, id: string): value is SharedFile {
	if (!value || typeof value !== "object" || Array.isArray(value)) return false;
	const { relPath, name, mediaType, size } = value as Record<string, unknown>;
	return (
		typeof relPath === "string" &&
		isShareFileRelPath(id, relPath) &&
		typeof name === "string" &&
		name.trim().length > 0 &&
		typeof mediaType === "string" &&
		mediaType.trim().length > 0 &&
		typeof size === "number" &&
		Number.isInteger(size) &&
		size >= 0
	);
}

/** The payload a file holds, or null when the file is not one. A file whose id
 * and name disagree is refused: it would otherwise be deleted by a name that
 * is not its own, or offered twice. A file-only share may carry empty text,
 * but a share without files still needs something to say. */
export function parseSharePayload(fileName: string, raw: string): SharedPayload | null {
	let value: unknown;
	try {
		value = JSON.parse(raw);
	} catch {
		return null;
	}
	if (!value || typeof value !== "object") return null;
	const { id, text, createdAt, files: rawFiles } = value as Record<string, unknown>;
	if (typeof id !== "string" || !id.trim() || isUnsafeShareId(id)) return null;
	if (typeof text !== "string") return null;
	if (typeof createdAt !== "string" || !createdAt) return null;
	if (fileName !== shareFileName(id)) return null;

	let files: SharedFile[] | undefined;
	if (rawFiles !== undefined) {
		if (!Array.isArray(rawFiles) || rawFiles.length > MAX_ATTACHMENTS) return null;
		if (!rawFiles.every((file) => isSharedFile(file, id))) return null;
		if (rawFiles.length > 0) {
			files = rawFiles.map((file) => ({
				relPath: file.relPath,
				name: file.name,
				mediaType: file.mediaType,
				size: file.size,
			}));
		}
	}
	if (!text.trim() && !files) return null;
	return files ? { id, text, createdAt, files } : { id, text, createdAt };
}

/** Every share waiting to be placed, oldest first. A file that cannot be read
 * or parsed is left alone: it may be half-written, and deleting it would throw
 * away what the person shared. */
export async function pendingShares(port: SharePort): Promise<SharedPayload[]> {
	const shares: SharedPayload[] = [];
	for (const name of await port.list()) {
		if (!isShareFileName(name)) continue;
		let raw: string;
		try {
			raw = await port.read(name);
		} catch {
			continue;
		}
		const payload = parseSharePayload(name, raw);
		if (payload) shares.push(payload);
	}
	return shares.sort((left, right) => Date.parse(left.createdAt) - Date.parse(right.createdAt));
}

/** Drops a share that has been placed or explicitly discarded. The JSON goes
 * first: a crash between the two deletes then leaves only orphaned files,
 * never a JSON record pointing at files that are already gone. Removing the
 * files is best effort, since the record is what offers the share again. */
export async function completeShare(port: SharePort, id: string): Promise<void> {
	await port.remove(shareFileName(id));
	try {
		await port.removeDir?.(shareFilesDirRelPath(id));
	} catch {
		// An orphaned directory is pruned by the extension's next share.
	}
}
