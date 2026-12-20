// Files (spec 10.1): everything the session wrote or linked, one
// row per file, newest write first, and whether each is new or changed since
// you last opened it.
import type { SessionURL } from "@evener/appwire-client";
import { type FileReference, resolveFileLink, type ServedRoots } from "@evener/appwire-client/docContent";
import type { LastRead } from "./documentMemory";
import type { DocumentReference } from "./documentReferences";
import { type DocumentKind, documentKind } from "./documentSource";

export interface SessionDocument {
	/** The path inside the root that holds the file, as the Reader reads it. */
	path: string;
	kind: DocumentKind;
	updatedAt?: string;
	/** The binding for a document in a retained root (artifacts, scratch),
	 * where its path inside the root alone names a different file in the
	 * folder. Absent means the session's working directory. */
	reference?: FileReference;
}

function time(value: string | undefined): number {
	const parsed = value ? Date.parse(value) : Number.NaN;
	return Number.isFinite(parsed) ? parsed : Number.NEGATIVE_INFINITY;
}

/** One row per file the session wrote, named or linked, carrying its newest
 * write: two names for one file are one row. References arrive bound to their
 * served root, so a retained-root file is not rebound against the folder;
 * links resolve through the session's served roots. Newest write first; files
 * with no write time follow in the order they appeared. A file link outside
 * every served root is left out, because the hub serves nothing there. */
export function sessionDocuments(
	references: readonly DocumentReference[],
	links: readonly SessionURL[],
	cwd: string,
	served?: ServedRoots,
): SessionDocument[] {
	const byFile = new Map<string, SessionDocument>();
	const add = (reference: FileReference, updatedAt: string | undefined) => {
		const known = byFile.get(reference.readTarget);
		const newest = time(updatedAt) > time(known?.updatedAt) ? updatedAt : known?.updatedAt;
		byFile.set(reference.readTarget, {
			path: reference.path,
			kind: documentKind(reference.path),
			...(reference.root === undefined ? {} : { reference }),
			...(newest ? { updatedAt: newest } : {}),
		});
	};
	for (const { reference, updatedAt } of references) add(reference, updatedAt);
	for (const link of links) {
		const bound = resolveFileLink(link.url, cwd, served);
		if (bound !== undefined) add(bound, undefined);
	}
	const rows = [...byFile.values()].map((document) => ({ document, at: time(document.updatedAt) }));
	rows.sort((a, b) => (a.at === b.at ? 0 : b.at - a.at));
	return rows.map(({ document }) => document);
}

export type Freshness = "new" | "changed" | "read";

/** A Files row's and a document chip's blue dot (spec 10.1, 8.2): new until
 * you've opened it; changed when the session wrote it after the write you
 * last read. Both are hub times, so the phone's clock never matters; without
 * both, it can't tell, and says nothing. */
export function documentFreshness(lastRead: LastRead | null, updatedAt: string | undefined): Freshness {
	if (!lastRead) return "new";
	const seen = time(lastRead.updatedAt);
	return seen > Number.NEGATIVE_INFINITY && time(updatedAt) > seen ? "changed" : "read";
}
