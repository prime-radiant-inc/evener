import { describe, expect, it } from "vitest";
import type { ItemModel, TurnModel } from "@evener/appwire-client";
import { messageDocuments, scanSession } from "./documentReferences";

const cwd = "/home/jesse/git/evener";
const FENCE = "`".repeat(3);
const none = new Set<string>();

const said = (id: string, text: string): ItemModel => ({ id, turnId: "t", type: "agentMessage", text });
const wrote = (id: string, tool: string, path: string, completedAt?: string, error?: string): ItemModel => ({
	id,
	turnId: "t",
	type: "commandExecution",
	text: "",
	toolName: tool,
	argumentsJSON: JSON.stringify({ file_path: path, content: "x" }),
	...(completedAt ? { completedAt } : {}),
	...(error ? { error } : {}),
});
const turn = (id: string, items: ItemModel[], completedAt?: string): TurnModel => ({
	id,
	status: "completed",
	items,
	...(completedAt ? { completedAt } : {}),
});
const bound = (path: string, provenance: "relative" | "absolute" = "relative") => ({
	path,
	cwd,
	readTarget: `${cwd}/${path}`,
	provenance,
});

describe("a path inside the session's folder", () => {
	it("trims outer whitespace from tool paths before binding, preserving internal spaces", () => {
		const at = "2026-09-26T11:45:00.000Z";
		const turns = [
			turn("t1", [
				wrote("a", "write_file", `  ${cwd}/docs/plan.md\t`, at),
				wrote("b", "edit_file", "  docs/with space.md  ", at),
			]),
		];
		const scan = scanSession(turns, cwd);
		expect(scan.writes).toEqual(
			new Map([
				[`${cwd}/docs/plan.md`, at],
				[`${cwd}/docs/with space.md`, at],
			]),
		);
		expect(scan.written).toEqual(new Set([`${cwd}/docs/plan.md`, `${cwd}/docs/with space.md`]));
		expect(scan.references).toEqual([
			{ reference: bound("docs/plan.md", "absolute"), updatedAt: at },
			{ reference: bound("docs/with space.md"), updatedAt: at },
		]);
	});

	it("is relative, without a leading ./, and nothing outside the folder is one", () => {
		const at = "2026-09-26T11:45:00.000Z";
		const turns = [
			turn("t1", [
				wrote("a", "write_file", "/home/jesse/git/evener/docs/plan.md", at),
				wrote("b", "write_file", "./docs/other.md", at),
				wrote("c", "write_file", "/etc/hosts", at),
				wrote("d", "write_file", "../other/plan.md", at),
				wrote("e", "write_file", "./", at),
			]),
		];
		const scan = scanSession(turns, cwd);
		expect([...scan.writes.keys()]).toEqual([`${cwd}/docs/plan.md`, `${cwd}/docs/other.md`]);
		expect(scan.references.map(({ reference }) => reference.path)).toEqual(["docs/plan.md", "docs/other.md"]);
	});
});

describe("the documents a message names (spec 8.2)", () => {
	it("finds inline code and link targets in reading order, each once", () => {
		const markdown = [
			"The plan is in `docs/superpowers/plans/2026-09-25-settle-race.md`; see [the spec](docs/superpowers/specs/x.md).",
			"",
			"- Fixed `/home/jesse/git/evener/agent/retirement.go:1977`",
			"- Again `./docs/superpowers/plans/2026-09-25-settle-race.md`",
			"",
			"| File | Why |",
			"| --- | --- |",
			"| `internal/hubcore/tree.go` | the lock |",
		].join("\n");
		expect(messageDocuments(markdown, cwd, none)).toEqual([
			bound("docs/superpowers/plans/2026-09-25-settle-race.md"),
			bound("docs/superpowers/specs/x.md"),
			bound("agent/retirement.go", "absolute"),
			bound("internal/hubcore/tree.go"),
		]);
	});

	it("reads local targets, including a file URL inside the folder, but excludes paths outside it", () => {
		expect(messageDocuments("[plan](file:///home/jesse/git/evener/docs/plan.md)", cwd, none)).toEqual([
			bound("docs/plan.md", "absolute"),
		]);
		expect(messageDocuments("[hosts](file:///etc/hosts)", cwd, none)).toEqual([]);
		expect(messageDocuments("[`plan.md`](docs/plan.md)", cwd, none)).toEqual([bound("docs/plan.md")]);
		expect(
			messageDocuments(
				"[`docs/plan.md`](https://github.com/prime-radiant-inc/evener/blob/main/docs/plan.md)",
				cwd,
				none,
			),
		).toEqual([]);
	});

	it("discovers prose with the same normalized URI identity as inline actions", () => {
		expect(
			messageDocuments(
				"Spec: docs/./plan.md:12. [R](./docs/a%26b.md) `src/main.go` `lunaroute/deepseek-4.1-flash` `ios/Makefile`",
				cwd,
				none,
			),
		).toEqual([bound("docs/plan.md"), bound("docs/a&b.md"), bound("src/main.go")]);
	});

	it("rejects adjacent traversal formatting and literal percent decoding", () => {
		expect(messageDocuments("../**docs/plan.md** `docs/100%25.md` [R](./docs/100%25.md)", cwd, none)).toEqual([
			bound("docs/100%25.md"),
			bound("docs/100%.md"),
		]);
	});

	it("names nothing for commands, directories, web links, files outside the folder, or fenced code", () => {
		const markdown = [
			"Run `go test ./agent/...` in `src/` and read https://example.test/a.md or [PR](https://github.com/x/y/pull/1).",
			"Also `/etc/hosts` and `../other/plan.md`.",
			"",
			`${FENCE}sh`,
			"cat docs/plan.md",
			FENCE,
		].join("\n");
		expect(messageDocuments(markdown, cwd, none)).toEqual([]);
	});

	it("takes a bare file name only when the session wrote that file", () => {
		expect(messageDocuments("Updated `README.md`.", cwd, none)).toEqual([]);
		expect(messageDocuments("Updated `README.md`.", cwd, new Set([`${cwd}/README.md`]))).toEqual([bound("README.md")]);
	});

	it("takes a bare file name the session wrote with no time it can read", () => {
		const turns = [turn("t1", [wrote("w", "write_file", "README.md")])];
		const { written } = scanSession(turns, cwd);
		expect(written).toEqual(new Set([`${cwd}/README.md`]));
		expect(messageDocuments("Updated `README.md`.", cwd, written)).toEqual([bound("README.md")]);
	});
});

describe("when the session wrote each file", () => {
	it("keeps the newest successful write or edit inside the folder", () => {
		const turns = [
			turn("turn-1", [
				wrote("a", "write_file", "/home/jesse/git/evener/docs/plan.md", "2026-09-26T11:39:00.000Z"),
				wrote("b", "write_file", "/etc/hosts", "2026-09-26T11:40:00.000Z"),
				wrote("c", "edit_file", "docs/plan.md", "2026-09-26T11:50:00.000Z", "old_string not found"),
				wrote("d", "read_file", "docs/other.md", "2026-09-26T11:41:00.000Z"),
			]),
			turn("turn-2", [wrote("e", "edit_file", "./docs/plan.md")], "2026-09-26T11:45:00.000Z"),
			turn("turn-3", [wrote("f", "write_file", "docs/undated.md")]),
		];
		expect(scanSession(turns, cwd).writes).toEqual(new Map([[`${cwd}/docs/plan.md`, "2026-09-26T11:45:00.000Z"]]));
	});
});

describe("files changed through apply_patch", () => {
	const patched = (id: string, patch: string, completedAt?: string, error?: string): ItemModel => ({
		id,
		turnId: "t",
		type: "commandExecution",
		text: "",
		toolName: "apply_patch",
		argumentsJSON: JSON.stringify({ patch }),
		...(completedAt ? { completedAt } : {}),
		...(error ? { error } : {}),
	});
	const PATCH = [
		"*** Begin Patch",
		"*** Add File: docs/new.md",
		"+# New",
		"*** Update File: docs/plan.md",
		"@@",
		"-old",
		"+new",
		"*** Update File: docs/draft.md",
		"*** Move to: docs/final.md",
		"@@",
		"-a",
		"+b",
		"*** Delete File: docs/gone.md",
		"*** Update File: /etc/hosts",
		"@@",
		"-x",
		"+y",
		"*** End Patch",
	].join("\n");

	it("counts each file a patch adds or updates inside the folder, under its new name when it moves", () => {
		const at = "2026-09-26T11:50:00.000Z";
		expect(scanSession([turn("t1", [patched("p", PATCH, at)])], cwd).writes).toEqual(
			new Map([
				[`${cwd}/docs/new.md`, at],
				[`${cwd}/docs/plan.md`, at],
				[`${cwd}/docs/final.md`, at],
			]),
		);
	});

	it("counts nothing from a patch that failed", () => {
		expect(
			scanSession([turn("t1", [patched("p", PATCH, "2026-09-26T11:50:00.000Z", "hunk failed")])], cwd).writes,
		).toEqual(new Map());
	});
});

describe("every document the session named or wrote (spec 10.1)", () => {
	it("lists a file the session wrote with no time it can read, without an age", () => {
		expect(scanSession([turn("t1", [wrote("w", "write_file", "docs/undated.md")])], cwd).references).toEqual([
			{ reference: bound("docs/undated.md") },
		]);
	});

	it("lists each once, in the order it first appeared, with its newest write", () => {
		const turns = [
			turn("turn-1", [
				said("m1", "Drafted `docs/a.md`; the fix goes in `agent/x.go`."),
				wrote("w1", "write_file", "docs/b.md", "2026-09-26T11:39:00.000Z"),
			]),
			turn("turn-2", [
				wrote("w2", "edit_file", "docs/a.md", "2026-09-26T11:45:00.000Z"),
				said("m2", "Revised `docs/a.md` and `docs/b.md`."),
			]),
		];
		expect(scanSession(turns, cwd).references).toEqual([
			{ reference: bound("docs/a.md"), updatedAt: "2026-09-26T11:45:00.000Z" },
			{ reference: bound("agent/x.go") },
			{ reference: bound("docs/b.md"), updatedAt: "2026-09-26T11:39:00.000Z" },
		]);
	});
});

describe("documents under a retained served root", () => {
	const artifactsDir = "/state/proj/sessions/s1/artifacts";
	const scratchDir = "/tmp/evener-scratch/s1";
	const served = { artifactsDir, scratchDir };
	const artifactsReport = {
		path: "report.md",
		cwd: artifactsDir,
		readTarget: `${artifactsDir}/report.md`,
		provenance: "absolute" as const,
		root: "artifacts" as const,
	};

	it("binds writes into artifacts or scratch and keys their writes by full target", () => {
		const at = "2026-09-26T11:45:00.000Z";
		const turns = [
			turn("t1", [
				wrote("a", "write_file", `${artifactsDir}/report.md`, at),
				wrote("b", "write_file", `${scratchDir}/notes.txt`),
			]),
		];
		expect(scanSession(turns, cwd, served).written).toEqual(
			new Set([`${artifactsDir}/report.md`, `${scratchDir}/notes.txt`]),
		);
		expect(scanSession(turns, cwd, { artifactsDir }).written).toEqual(new Set([`${artifactsDir}/report.md`]));
		expect(scanSession(turns, cwd, served).writes).toEqual(new Map([[`${artifactsDir}/report.md`, at]]));
	});

	it("names a served-root file a message links, even without a write", () => {
		const markdown = `See [the report](file://${artifactsDir}/report.md).`;
		expect(messageDocuments(markdown, cwd, none, served)).toEqual([artifactsReport]);
		expect(scanSession([turn("t1", [said("m", markdown)])], cwd, served).references).toEqual([
			{ reference: artifactsReport },
		]);
	});

	it("keeps same-name files in the folder and artifacts root distinct, with their own writes", () => {
		const cwdAt = "2026-09-26T11:39:00.000Z";
		const artifactsAt = "2026-09-26T11:45:00.000Z";
		const cwdReport = {
			path: "report.md",
			cwd,
			readTarget: `${cwd}/report.md`,
			provenance: "relative" as const,
		};
		const turns = [
			turn("t1", [
				wrote("a", "write_file", `${artifactsDir}/report.md`, artifactsAt),
				wrote("b", "write_file", "report.md", cwdAt),
				said("m", `Wrote [the report](file://${artifactsDir}/report.md) and \`report.md\`.`),
			]),
		];
		expect(scanSession(turns, cwd, served).references).toEqual([
			{ reference: artifactsReport, updatedAt: artifactsAt },
			{ reference: cwdReport, updatedAt: cwdAt },
		]);
	});
});
