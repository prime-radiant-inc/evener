// The documents a session's transcript names (spec 8.2, ruling 28): a path the
// agent writes in a message becomes a document chip under that message, and
// the session's own write of that file gives the chip its age. The Files
// sheet lists the same documents, plus the files the session wrote without
// naming them (spec 10.1).
import type { TurnModel } from "@evener/appwire-client";
import { bindServedPath, type FileReference, type ServedRoots } from "@evener/appwire-client/docContent";
import { markdownFileReferences } from "./markdownFileReferences";

/** A document the session named or wrote, bound to whichever served root holds it. */
export interface DocumentReference {
	/** The file's binding, including which served root holds it. */
	reference: FileReference;
	/** When the session last wrote it (a hub time); absent for a file it only named. */
	updatedAt?: string;
}

/** The tools that write a whole file or edit one in place, by their
 * `file_path` argument. apply_patch, the editing tool OpenAI sessions use,
 * names its files inside its `patch` text instead (patchedFiles). */
const WRITING_TOOLS = new Set(["write_file", "edit_file"]);

/** The documents one message names, in order, each once: prose, inline code and
 * link targets that name a file inside one of the session's served roots. A
 * name needs a directory ("docs/plan.md") unless the session wrote that file,
 * so a passing "README.md" never becomes a chip for a file that isn't there;
 * a served-root reference names its root, so it always has one. Fenced code
 * is code, not a reference. `written` is the files' full read targets,
 * whatever their write time. */
export function messageDocuments(
	markdown: string,
	cwd: string,
	written: ReadonlySet<string>,
	served?: ServedRoots,
): FileReference[] {
	const documents: FileReference[] = [];
	const seen = new Set<string>();
	for (const { reference } of markdownFileReferences(markdown, cwd, served)) {
		if (seen.has(reference.readTarget)) continue;
		if (reference.root !== undefined || reference.path.includes("/") || written.has(reference.readTarget)) {
			seen.add(reference.readTarget);
			documents.push(reference);
		}
	}
	return documents;
}

function argument(argumentsJSON: string | undefined, name: string): string | undefined {
	if (!argumentsJSON) return undefined;
	try {
		const args: unknown = JSON.parse(argumentsJSON);
		const value = typeof args === "object" && args !== null ? (args as Record<string, unknown>)[name] : undefined;
		return typeof value === "string" ? value : undefined;
	} catch {
		return undefined;
	}
}

// The files a v4a patch leaves behind (agent/internal/tool/apply_patch.go):
// each file it adds or updates, under its new name when "*** Move to:"
// follows. A deleted file is gone, so it isn't one.
function patchedFiles(patch: string): string[] {
	const files: string[] = [];
	const lines = patch.split("\n");
	for (const [index, line] of lines.entries()) {
		const added = /^\*\*\* Add File: (.+)$/.exec(line);
		const updated = /^\*\*\* Update File: (.+)$/.exec(line);
		const moved = updated ? /^\*\*\* Move to: (.+)$/.exec(lines[index + 1] ?? "") : null;
		const file = (moved ?? added ?? updated)?.[1]?.trim();
		if (file) files.push(file);
	}
	return files;
}

/** The files one successful tool call wrote, bound to whichever served root holds them. */
function writtenFiles(item: TurnModel["items"][number], cwd: string, served?: ServedRoots): FileReference[] {
	if (!item.toolName || item.error !== undefined) return [];
	let named: string[] = [];
	if (WRITING_TOOLS.has(item.toolName)) {
		const file = argument(item.argumentsJSON, "file_path");
		named = file === undefined ? [] : [file];
	} else if (item.toolName === "apply_patch") named = patchedFiles(argument(item.argumentsJSON, "patch") ?? "");
	return named.flatMap((file) => bindServedPath(file.trim(), cwd, served) ?? []);
}

function later(a: string | undefined, b: string | undefined): string | undefined {
	if (a === undefined) return b;
	if (b === undefined) return a;
	return Date.parse(b) > Date.parse(a) ? b : a;
}

/** The documents one scan of the session's turns finds, and its write state:
 * each file's newest write time (only successful writes with a parseable time)
 * and every written file's read target, whatever its write time. */
export interface SessionScan {
	references: DocumentReference[];
	writes: Map<string, string>;
	written: Set<string>;
}

/** Scan the session's turns once: collect its first binding per read target
 * and its write state, then keep the named files that have a directory or a
 * served root, plus every file the session wrote. */
export function scanSession(turns: readonly TurnModel[], cwd: string, served?: ServedRoots): SessionScan {
	const firstByFile = new Map<string, FileReference>();
	const writes = new Map<string, string>();
	const written = new Set<string>();
	const remember = (reference: FileReference) => {
		if (!firstByFile.has(reference.readTarget)) firstByFile.set(reference.readTarget, reference);
	};
	for (const turn of turns)
		for (const item of turn.items) {
			const references = writtenFiles(item, cwd, served);
			if (references.length > 0) {
				// ISO strings: the reducer converts the wire's epoch milliseconds.
				const at = item.completedAt ?? turn.completedAt;
				const timed = at !== undefined && Number.isFinite(Date.parse(at)) ? at : undefined;
				for (const reference of references) {
					const { readTarget } = reference;
					written.add(readTarget);
					if (timed !== undefined) writes.set(readTarget, later(writes.get(readTarget), timed) ?? timed);
					remember(reference);
				}
			}
			if (item.type === "agentMessage")
				for (const { reference } of markdownFileReferences(item.text, cwd, served)) remember(reference);
		}
	const references: DocumentReference[] = [];
	for (const reference of firstByFile.values()) {
		if (!written.has(reference.readTarget) && reference.root === undefined && !reference.path.includes("/")) continue;
		const updatedAt = writes.get(reference.readTarget);
		references.push(updatedAt === undefined ? { reference } : { reference, updatedAt });
	}
	return { references, writes, written };
}
