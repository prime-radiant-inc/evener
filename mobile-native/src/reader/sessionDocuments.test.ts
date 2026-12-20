import { describe, expect, it } from "vitest";
import { bindFilePath } from "@evener/appwire-client/docContent";
import { scanSession } from "./documentReferences";
import { documentFreshness, sessionDocuments } from "./sessionDocuments";

const cwd = "/home/jesse/git/evener";
function bound(path: string) {
	const reference = bindFilePath(path, cwd);
	if (!reference) throw new Error(`unbound test path: ${path}`);
	return reference;
}

describe("the session's documents (spec 10.1)", () => {
	it("lists what it wrote and linked, one row per file, newest write first", () => {
		expect(
			sessionDocuments(
				[
					{ reference: bound("docs/superpowers/plans/settle.md"), updatedAt: "2026-09-26T11:39:00.000Z" },
					{ reference: bound("docs/design/flake-triage.md"), updatedAt: "2026-09-26T11:52:00.000Z" },
					{ reference: bound("./docs/superpowers/plans/settle.md"), updatedAt: "2026-09-26T11:45:00.000Z" },
					{ reference: bound("agent/retirement.go") },
				],
				[
					{
						id: "u1",
						url: "file:///home/jesse/git/evener/docs/superpowers/plans/settle.md",
						label: "Settle race plan",
					},
					{ id: "u2", url: "https://github.com/prime-radiant-inc/evener/pull/2138", label: "PR 2138" },
					{ id: "u3", url: "file:///home/jesse/notes/todo.md" },
				],
				cwd,
			),
		).toEqual([
			{ path: "docs/design/flake-triage.md", kind: "Doc", updatedAt: "2026-09-26T11:52:00.000Z" },
			{ path: "docs/superpowers/plans/settle.md", kind: "Plan", updatedAt: "2026-09-26T11:45:00.000Z" },
			{ path: "agent/retirement.go", kind: "Code" },
		]);
	});

	it("leaves out a link that is not a file link, names no path, or points outside the session's folders", () => {
		expect(
			sessionDocuments(
				[],
				[
					{ id: "u1", url: "file://server/share/x.md" },
					{ id: "u2", url: "file:///home/jesse/notes/todo.md" },
					{ id: "u3", url: "https://github.com/prime-radiant-inc/evener/docs/plan.md" },
					{ id: "u4", url: "javascript:alert(1)" },
				],
				cwd,
			),
		).toEqual([]);
	});

	it("lists a file link inside the session's artifacts or scratch root, with its binding", () => {
		const artifactsDir = "/state/proj/sessions/s1/artifacts";
		const scratchDir = "/tmp/evener-scratch/s1";
		expect(
			sessionDocuments(
				[],
				[
					{ id: "u1", url: `file://${artifactsDir}/report.md`, label: "report" },
					{ id: "u2", url: `file://${scratchDir}/notes.txt`, label: "notes" },
				],
				cwd,
				{ artifactsDir, scratchDir },
			),
		).toEqual([
			{
				path: "report.md",
				kind: "Doc",
				reference: {
					path: "report.md",
					cwd: artifactsDir,
					readTarget: `${artifactsDir}/report.md`,
					provenance: "absolute",
					root: "artifacts",
				},
			},
			{
				path: "notes.txt",
				kind: "Code",
				reference: {
					path: "notes.txt",
					cwd: scratchDir,
					readTarget: `${scratchDir}/notes.txt`,
					provenance: "absolute",
					root: "scratch",
				},
			},
		]);
	});

	it("keeps a written artifacts file and a same-name folder file distinct, with their own ages", () => {
		const artifactsDir = "/state/proj/sessions/s1/artifacts";
		const artifactsAt = "2026-09-26T11:45:00.000Z";
		const cwdAt = "2026-09-26T11:39:00.000Z";
		const turns = [
			{
				id: "t1",
				status: "completed" as const,
				items: [
					{
						id: "a",
						turnId: "t1",
						type: "commandExecution" as const,
						text: "",
						toolName: "write_file",
						argumentsJSON: JSON.stringify({ file_path: `${artifactsDir}/report.md`, content: "x" }),
						completedAt: artifactsAt,
					},
					{
						id: "b",
						turnId: "t1",
						type: "commandExecution" as const,
						text: "",
						toolName: "write_file",
						argumentsJSON: JSON.stringify({ file_path: "report.md", content: "x" }),
						completedAt: cwdAt,
					},
				],
			},
		];
		expect(sessionDocuments(scanSession(turns, cwd, { artifactsDir }).references, [], cwd, { artifactsDir })).toEqual([
			{
				path: "report.md",
				kind: "Doc",
				updatedAt: artifactsAt,
				reference: {
					path: "report.md",
					cwd: artifactsDir,
					readTarget: `${artifactsDir}/report.md`,
					provenance: "absolute",
					root: "artifacts",
				},
			},
			{ path: "report.md", kind: "Doc", updatedAt: cwdAt },
		]);
	});
});

describe("new or changed since you last opened it", () => {
	const read = { blocks: [], readAt: 1, updatedAt: "2026-09-26T11:39:00.000Z" };
	it.each([
		[null, "2026-09-26T11:39:00.000Z", "new"],
		[null, undefined, "new"],
		[read, "2026-09-26T11:39:00.000Z", "read"],
		[read, "2026-09-26T11:45:00.000Z", "changed"],
		[read, undefined, "read"],
		[{ blocks: [], readAt: 1 }, "2026-09-26T11:45:00.000Z", "read"],
	] as const)("last read %o, written %s: %s", (lastRead, updatedAt, expected) => {
		expect(documentFreshness(lastRead, updatedAt)).toBe(expected);
	});
});
