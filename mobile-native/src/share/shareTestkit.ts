// Fixtures for the share suites: a payload, a file name, and an in-memory
// directory that answers as the app group's does.
import type { SharePort, SharedPayload } from "./sharePayload";
import { shareFileName } from "./sharePayload";

const HOUR = 60 * 60 * 1000;

export function share(id: string, at: number): SharedPayload {
	return { id, text: `text ${id}`, createdAt: new Date(at).toISOString() };
}

/** A directory of share files that answers immediately. `binaryFiles` are the
 * copied files a share left under `share-files/<id>/`, keyed by relative path
 * with their base64 content. */
export function sharePort(shares: SharedPayload[], binaryFiles: Record<string, string> = {}): SharePort {
	const files = new Map(shares.map((entry) => [shareFileName(entry.id), entry]));
	const binary = new Map(Object.entries(binaryFiles));
	return {
		async list() {
			return [...files.keys()];
		},
		async read(name) {
			const entry = files.get(name);
			if (!entry) throw new Error("gone");
			return JSON.stringify(entry);
		},
		async remove(name) {
			files.delete(name);
		},
		async readFileBase64(relPath) {
			const value = binary.get(relPath);
			if (value === undefined) throw new Error("gone");
			return value;
		},
		fileUri(relPath) {
			return binary.has(relPath) ? `file:///app-group/${relPath}` : null;
		},
		async removeDir(relPath) {
			for (const key of [...binary.keys()]) {
				if (key.startsWith(`${relPath}/`)) binary.delete(key);
			}
		},
	};
}

export { HOUR };
