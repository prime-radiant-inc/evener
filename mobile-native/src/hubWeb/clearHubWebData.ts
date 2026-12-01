import { usesHubWorkspace } from "../workspaceAvailability";
import { sharedHubTranscriptCache } from "./hubTranscriptCache";

export const CLEAR_HUB_SQLITE_WAIT_MS = 2_000;

/**
 * Deletes the hub's rows from the transcript cache without letting a stalled
 * database call wedge the caller. A timed-out deletion still finishes in the
 * background, and its hub id stays in the pending list until a later sweep.
 */
function deleteCachedHub(id: string): Promise<void> {
	const deletion = sharedHubTranscriptCache().deleteHub(id);
	return new Promise((resolve, reject) => {
		const timer = setTimeout(() => {
			reject(new Error("Timed out clearing this hub’s transcript cache."));
		}, CLEAR_HUB_SQLITE_WAIT_MS);
		deletion.then(
			() => {
				clearTimeout(timer);
				resolve();
			},
			(error: unknown) => {
				clearTimeout(timer);
				reject(error);
			},
		);
	});
}

export async function clearHubWebData(id: string): Promise<void> {
	if (!usesHubWorkspace()) return;

	let webError: unknown;
	try {
		const { default: web } = await import("react-native-webview/lib/NativeRNCWebViewModule");
		if (!web.clearWebsiteDataStore) throw new Error("The iPhone could not clear this hub’s web data.");
		await web.clearWebsiteDataStore(id);
	} catch (error) {
		webError = error;
	}

	let cacheError: unknown;
	try {
		await deleteCachedHub(id);
	} catch (error) {
		cacheError = error;
	}

	if (cacheError) throw cacheError;
	if (webError) throw webError;
}
