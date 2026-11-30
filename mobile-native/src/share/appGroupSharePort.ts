// The app group the share extension writes into, and the app reads back. The
// identifier is the app's bundle id with the group. prefix, the same default
// @bacons/apple-targets applies to the extension's entitlements, so the two
// sides can't drift apart in configuration without this changing too.
import { Directory, File, Paths } from "expo-file-system";
import { isShareFileName, type SharePort } from "./sharePayload";

export const SHARE_APP_GROUP = "group.com.primeradiant.evener.native";

/** One file in the share directory. */
export interface ShareGroupEntry {
	name: string;
	text(): Promise<string>;
	/** The file's bytes as base64, for a shared file the app hands to the web
	 * composer. */
	base64?(): Promise<string>;
	/** A URI a native file viewer can open. */
	uri?: string;
	delete(): void;
}

/** The slice of expo-file-system's Directory this port needs, so tests can
 * hand in a directory of their own. */
export interface ShareGroupDirectory {
	exists: boolean;
	list(): ShareGroupEntry[];
	/** The entry named `name`, or null when the directory has no such file.
	 * Reads and deletes go through it, so neither re-enumerates the
	 * directory. */
	file(name: string): ShareGroupEntry | null;
	/** The entry at `segments` below the container, or null when it is not a
	 * file. Segments have already been confined by `parseConfinedRelPath`. */
	nestedFile?(segments: string[]): ShareGroupEntry | null;
	/** The directory at `segments` below the container, or null when it does
	 * not exist. */
	nestedDir?(segments: string[]): { exists: boolean; delete(): void } | null;
}

/** The path segments of a `share-files/<id>/<name>` relative path, or null
 * when the path could escape the share directory. The JSON shares live at the
 * container's root; shared files live only under the one `share-files` root. */
function parseConfinedRelPath(relPath: string): string[] | null {
	if (relPath.includes("\\") || relPath.includes("\0")) return null;
	const segments = relPath.split("/");
	if (segments.length < 2 || segments[0] !== "share-files") return null;
	for (const segment of segments) {
		if (!segment || segment === "." || segment === "..") return null;
	}
	return segments;
}

/** expo-file-system's Directory, narrowed to what this port reads. A file is
 * resolved by path (`new File`), never by listing: one share pass lists the
 * directory once, however many files it holds. */
function entriesOf(directory: {
	exists: boolean;
	list(): Array<{ name: string; text(): Promise<string>; delete(): void }>;
	uri: string;
}): ShareGroupDirectory {
	return {
		exists: directory.exists,
		list: () => directory.list(),
		file(name) {
			const file = new File(directory.uri, name);
			return file.exists ? file : null;
		},
		nestedFile(segments) {
			const file = new File(directory.uri, ...segments);
			return file.exists ? file : null;
		},
		nestedDir(segments) {
			const nested = new Directory(directory.uri, ...segments);
			return { exists: nested.exists, delete: () => nested.delete() };
		},
	};
}

/** The App Group container, or null when the entitlement is missing (a build
 * without the extension's app group). */
export function sharedContainer(): ShareGroupDirectory | null {
	try {
		const directory = Paths.appleSharedContainers[SHARE_APP_GROUP];
		return directory ? entriesOf(directory as never) : null;
	} catch {
		return null;
	}
}

/** The share directory as the app's intake reads it. `directory` is resolved on
 * every call, so a container that appears after launch is picked up. */
export function appGroupSharePort(directory: () => ShareGroupDirectory | null = sharedContainer): SharePort {
	const find = (name: string) => {
		const group = directory();
		if (!group || !group.exists) return null;
		return group.file(name);
	};
	return {
		async list() {
			const group = directory();
			if (!group || !group.exists) return [];
			return group
				.list()
				.map((entry) => entry.name)
				.filter(isShareFileName);
		},
		async read(name) {
			const entry = find(name);
			if (!entry) throw new Error(`Share ${name} is no longer there.`);
			return entry.text();
		},
		async remove(name) {
			find(name)?.delete();
		},
		async readFileBase64(relPath) {
			const segments = parseConfinedRelPath(relPath);
			if (!segments) throw new Error(`Share file ${relPath} is outside the share directory.`);
			const group = directory();
			const entry = group?.exists ? group.nestedFile?.(segments) : null;
			if (!entry) throw new Error(`Share file ${relPath} is no longer there.`);
			if (!entry.base64) throw new Error(`Share file ${relPath} cannot be read.`);
			return entry.base64();
		},
		fileUri(relPath) {
			const segments = parseConfinedRelPath(relPath);
			if (!segments) return null;
			const group = directory();
			if (!group || !group.exists) return null;
			return group.nestedFile?.(segments)?.uri ?? null;
		},
		async removeDir(relPath) {
			const segments = parseConfinedRelPath(relPath);
			if (!segments) return;
			const group = directory();
			if (!group || !group.exists) return;
			group.nestedDir?.(segments)?.delete();
		},
	};
}
