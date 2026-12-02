// The real download and share sheet for shareDocument's seam. Kept apart so
// the seam itself has no native imports and tests can load it.
import { hostIdOf, LOCAL_HOST } from "@evener/appwire-client";
import { docDownloadURL, docImageURL, filenameOf, isImagePath } from "@evener/appwire-client/docContent";
import { Directory, File, Paths } from "expo-file-system";
import * as Sharing from "expo-sharing";
import { docAuthHeaders } from "../nativeDocPort";
import {
	type DocumentShareTarget,
	shareDocument,
	shareFileBaseName,
	type ShareDocumentDeps,
	type StagedShare,
} from "./shareDocument";

/** Where a document waits while it is offered to another app. The cache, not
 * documents: the copy is disposable once the sheet closes, and iOS may purge
 * it. */
const SHARE_DIR = "evener-share";

/** Explicit downloads keep the file's own name, so each gets its own folder
 * under here rather than the sheet's uniquely prefixed file name. */
const DOWNLOAD_DIR = "downloads";

/** Saves the document to the cache through the hub's whole-file route, with
 * this hub's bearer token. iOS writes to a temporary location and moves the
 * file into place only on success, so a failed transfer leaves nothing. */
async function downloadForShare(target: DocumentShareTarget): Promise<StagedShare> {
	const cache = new Directory(Paths.cache, SHARE_DIR);
	const source = target.namePath ?? target.path;
	let directory = cache;
	let name = shareFileBaseName(target.sessionRef, source);
	if (target.explicitDownload) {
		// Two uploads can share a display name, so the folder is keyed by the
		// staged path while the file offered carries the display name.
		directory = new Directory(new Directory(cache, DOWNLOAD_DIR), shareFileBaseName(target.sessionRef, target.path));
		name = filenameOf(source);
	}
	directory.create({ intermediates: true, idempotent: true });
	const destination = new File(directory, name);
	const whole = target.explicitDownload || hostIdOf(target.sessionRef) === LOCAL_HOST || !isImagePath(target.path);
	const url = whole
		? docDownloadURL(target.origin, target.sessionRef, target.path, target.explicitDownload ? source : undefined)
		: docImageURL(target.origin, target.sessionRef, target.path);
	const file = await File.downloadFileAsync(url, destination, {
		headers: docAuthHeaders(target.token),
		idempotent: true,
	});
	if (!target.explicitDownload) return { url: file.uri };
	return { url: file.uri, release: () => removeExplicitCopy(file, directory) };
}

/** Reclaims only the file this download wrote, and its own per-transfer folder
 * once that is empty. It never reaches the shared downloads root, another
 * transfer's folder, or a copy the person saved elsewhere. */
function removeExplicitCopy(file: File, directory: Directory): void {
	if (file.exists) file.delete();
	if (directory.exists && directory.list().length === 0) directory.delete();
}

const deps: ShareDocumentDeps = {
	available: () => Sharing.isAvailableAsync(),
	download: downloadForShare,
	// UIActivityViewController, whose "Open in…" reaches every installed app
	// that handles the file's type.
	share: (url) => Sharing.shareAsync(url),
};

// One share at a time. iOS cannot present a second activity sheet over the
// first, and a second download would otherwise replace a file the open sheet
// is still offering. A share that fails does not block the next one.
let current: Promise<void> = Promise.resolve();

/** Saves one session document and opens the share sheet for it, after any
 * share already in flight finishes. */
export function shareSessionDocument(target: DocumentShareTarget): Promise<void> {
	const next = current.then(() => shareDocument(target, deps));
	current = next.catch(() => undefined);
	return next;
}
