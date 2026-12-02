import { describe, expect, it } from "vitest";
import type {
	ActivityDelegate,
	ActivityEntry,
	ActivityJob,
	ActivitySessionNode,
	ActivityTree,
} from "@evener/appwire-client";
import {
	subagentOutcome,
	subagentQuietWake,
	summaryTally,
	endedInStop,
	flattenActivity,
	flattenJobs,
	flattenSubagents,
	matchesSearch,
	sameModel,
	shellJobLabel,
	shellJobMeta,
	shellJobOwner,
	type SubagentRow,
	subagentLastLine,
	subagentSections,
	subagentState,
	subagentStateWord,
	subagentTitle,
	subagentWhy,
	runningSubagentCount,
	stripSegments,
	subtreeStopped,
	subtreeStops,
	timeInState,
} from "./subagentModel";

const NOW = Date.UTC(2026, 8, 26, 12, 0, 0);
const MIN = 60_000;
const ago = (ms: number) => new Date(NOW - ms).toISOString();

let jobs = 0;
function job(terminal: boolean, over: Partial<ActivityJob> = {}): ActivityJob {
	jobs += 1;
	return {
		jobId: `job-${jobs}`,
		ownerSessionId: "child",
		ownerRef: "local:child",
		type: "shell",
		status: terminal ? "completed" : "running",
		terminal,
		background: true,
		hasOutput: true,
		description: "command",
		startedAt: ago(2 * MIN),
		outputBytes: 0,
		...over,
	};
}
function session(ref: string, entries: ActivityEntry[] = []): ActivitySessionNode {
	return {
		kind: "session",
		sessionId: ref.slice(ref.indexOf(":") + 1),
		ref,
		label: ref,
		aggregate: "working",
		counts: { active: 0, failed: 0, completed: 0, complete: true },
		entries,
		branch: {},
	};
}
const entry = (delegate: ActivityDelegate): ActivityEntry => ({ kind: "delegate", delegate });
const delegate = (id: string, over: Partial<ActivityDelegate> = {}): ActivityDelegate => ({
	delegateId: id,
	childSessionId: id,
	childRef: `local:${id}`,
	type: "delegate",
	description: id,
	branch: {},
	...over,
});
const running = (id: string, over: Partial<ActivityDelegate> = {}) =>
	delegate(id, { runStartedAt: ago(4 * MIN), ...over });
const failed = (id: string, over: Partial<ActivityDelegate> = {}) =>
	delegate(id, { terminal: true, outcome: "failed", runStartedAt: ago(20 * MIN), runEndedAt: ago(6 * MIN), ...over });
const done = (id: string, over: Partial<ActivityDelegate> = {}) =>
	delegate(id, {
		terminal: true,
		outcome: "completed",
		runStartedAt: ago(30 * MIN),
		runEndedAt: ago(10 * MIN),
		...over,
	});
const tree = (...delegates: ActivityDelegate[]): ActivityTree => ({
	revision: 1,
	root: session("local:coord", delegates.map(entry)),
});
const rowOf = (d: ActivityDelegate) => flattenSubagents(tree(d))[0] as SubagentRow;

describe("a subagent's state is its own (spec 9)", () => {
	it.each([
		["running", running("a"), "running"],
		["queued, never started", delegate("q"), "running"],
		["failed", failed("b"), "failed"],
		["exhausted", failed("c", { outcome: "exhausted" }), "failed"],
		["completed", done("d"), "done"],
		["stopped", done("e", { outcome: "stopped" }), "done"],
		["cancelled", done("f", { outcome: "cancelled" }), "done"],
		["resumed after a failure", running("g", { outcome: "failed" }), "running"],
		// The daemon sets an outcome with every terminal run; a record that
		// somehow carries only a failed status still reads as failed.
		["failed, by its status alone", delegate("h", { terminal: true, status: "failed" }), "failed"],
	] as const)("%s", (_name, subject, expected) => {
		expect(subagentState(subject)).toBe(expected);
	});

	it("never takes on a child's failure: each subagent has its own row", () => {
		const parent = running("parent", { child: session("local:parent", [entry(failed("child"))]) });
		expect(flattenSubagents(tree(parent)).map((row) => [row.title, row.state])).toEqual([
			["parent", "running"],
			["child", "failed"],
		]);
	});

	it("counts the running subagents among any it is given", () => {
		const notStarted = delegate("t");
		expect(
			runningSubagentCount([running("a"), notStarted, failed("b"), done("c"), done("s", { outcome: "stopped" })]),
		).toBe(2);
		expect(runningSubagentCount([])).toBe(0);
	});

	it("says the state in the spec's words", () => {
		expect((["running", "failed", "done"] as const).map(subagentStateWord)).toEqual(["Running", "Failed", "Done"]);
	});

	it("knows a subagent a stop ended, by its outcome or else its status", () => {
		expect(endedInStop(done("s", { outcome: "stopped" }))).toBe(true);
		expect(endedInStop(done("c", { outcome: "cancelled" }))).toBe(true);
		expect(endedInStop(delegate("u", { terminal: true, status: "cancelled" }))).toBe(true);
		expect(endedInStop(done("d"))).toBe(false);
		expect(endedInStop(failed("f"))).toBe(false);
		expect(endedInStop(running("r", { outcome: "stopped" }))).toBe(false);
	});

	it("knows a stopped subagent, or one whose subtree was stopped", () => {
		expect(rowOf(done("s", { outcome: "stopped" })).stopped).toBe(true);
		expect(rowOf(done("d")).stopped).toBe(false);
		const failedParent = failed("p", { child: session("local:p", [entry(done("c", { outcome: "cancelled" }))]) });
		expect(subtreeStopped(failedParent)).toBe(true);
		expect(subtreeStopped(failed("p"))).toBe(false);
	});

	it("counts a subagent's own stop by the same rule its row reads", () => {
		const statusOnly = delegate("u", { terminal: true, status: "cancelled" });
		expect(rowOf(statusOnly).stopped).toBe(true);
		expect(subtreeStops(statusOnly)).toBe(1);
		expect(subtreeStops(done("s", { outcome: "stopped" }))).toBe(1);
		expect(subtreeStops(running("r", { outcome: "stopped" }))).toBe(0);
		expect(subtreeStops(done("d"))).toBe(0);
	});
});

describe("one flat list", () => {
	it("walks the tree depth first, names who started a nested subagent, and lists each once", () => {
		const nested = failed("Fix race in tree settle", {
			child: session("local:settle", [entry(running("Check drain ordering in tests"))]),
		});
		const rows = flattenSubagents(tree(nested, running("Run linux -race on agent"), nested));
		expect(rows.map((row) => [row.title, row.parentTitle ?? null, row.order])).toEqual([
			["Fix race in tree settle", null, 0],
			["Check drain ordering in tests", "Fix race in tree settle", 1],
			["Run linux -race on agent", null, 2],
		]);
		expect(rows[0]?.active).toBe(true);
		expect(rows[0]?.ref).toBe("local:Fix race in tree settle");
	});

	it("uses the durable name without changing a delegate's transcript target", () => {
		const named = delegate("worker", { name: "  Navigation observer  ", description: "Inspect every navigation path" });
		const row = rowOf(named);
		expect(row.title).toBe("Navigation observer");
		expect(row.ref).toBe("local:worker");
		expect(subagentTitle({ ...named, name: " " })).toBe("Inspect every navigation path");
	});

	it("titles a row with the short description, else the brief's first line, else the session", () => {
		expect(subagentTitle(delegate("x", { description: "  ", task: "Fix the settle race.\nThen report." }))).toBe(
			"Fix the settle race.",
		);
		expect(
			subagentTitle(
				delegate("x", { description: undefined, child: { ...session("local:x"), label: "Read the plan" } }),
			),
		).toBe("Read the plan");
		expect(subagentTitle(delegate("x", { description: undefined }))).toBe("local:x");
	});

	it("puts failed, then running, then done, each newest first by when it entered its state", () => {
		const sections = subagentSections(
			flattenSubagents(
				tree(
					failed("old failure", { runEndedAt: ago(30 * MIN) }),
					running("older run", { runStartedAt: ago(10 * MIN) }),
					failed("new failure", { runEndedAt: ago(2 * MIN) }),
					running("newer run", { runStartedAt: ago(1 * MIN) }),
					done("done early", { runEndedAt: ago(50 * MIN) }),
					done("done late", { runEndedAt: ago(5 * MIN) }),
					running("never timed", { runStartedAt: undefined }),
				),
			),
		);
		expect(sections.failed.map((row) => row.title)).toEqual(["new failure", "old failure"]);
		expect(sections.running.map((row) => row.title)).toEqual(["newer run", "older run", "never timed"]);
		expect(sections.done.map((row) => row.title)).toEqual(["done late", "done early"]);
	});
});

describe("authoritative summary tallies", () => {
	it("adds known resource counts while keeping any unknown resource unknown", () => {
		const counts = { known: true, total: 501, active: 400, failed: 20, completed: 81 };
		expect(summaryTally(counts, { known: true, total: 2, active: 1, failed: 1, completed: 0 })).toEqual({
			total: 503,
			running: 401,
			failed: 21,
			done: 81,
		});
		expect(summaryTally(counts, { ...counts, known: false })).toBeNull();
		expect(summaryTally(undefined)).toBeNull();
	});
});

describe("the strip", () => {
	it("combines all terminal outcomes into quiet history and preserves the running minimum", () => {
		const segments = stripSegments({ failed: 2, running: 32, done: 21 }, 361);
		expect(segments.map((segment) => segment.state)).toEqual(["running", "done"]);
		expect(segments.reduce((sum, segment) => sum + segment.width, 0) + 1).toBeCloseTo(361);
		expect(segments[0]?.width).toBeCloseTo((360 * 32) / 55);
		expect(stripSegments({ failed: 1, running: 0, done: 499 }, 300)).toEqual([]);
		expect(stripSegments({ failed: 0, running: 1, done: 999 }, 200)).toEqual([
			{ state: "running", width: 1 },
			{ state: "done", width: 198 },
		]);
	});

	it("draws no strip once nothing is running", () => {
		expect(stripSegments({ failed: 0, running: 0, done: 5 }, 200)).toEqual([]);
		expect(stripSegments({ failed: 5, running: 0, done: 0 }, 200)).toEqual([]);
		expect(stripSegments({ failed: 0, running: 0, done: 0 }, 200)).toEqual([]);
	});
});

describe("why lines on the fallbacks (ruling 6)", () => {
	it("names a failure's reason, with only the word taking the hue", () => {
		expect(subagentWhy(rowOf(failed("f", { reason: "go test exited 1 (3 times)\nsee the log" })), NOW)).toEqual({
			kind: "failed",
			word: "Failed",
			text: "go test exited 1 (3 times)",
		});
		expect(subagentWhy(rowOf(failed("f")), NOW)).toEqual({ kind: "failed", word: "Failed", text: "" });
	});

	// The hub's reason is a code; a failed run's cause rides beside it (#3327).
	it("names a failure by its cause, else its reason code in words", () => {
		expect(subagentWhy(rowOf(failed("f", { reason: "failed", error: "provider returned 500" })), NOW)).toEqual({
			kind: "failed",
			word: "Failed",
			text: "provider returned 500",
		});
		expect(subagentWhy(rowOf(failed("f", { reason: "runtime_lost" })), NOW)).toEqual({
			kind: "failed",
			word: "Failed",
			text: "runtime lost",
		});
	});

	it("opens a finished report, and says Stopped or Finished when there's nothing to quote", () => {
		expect(
			subagentWhy(rowOf(done("d", { reportPreview: "## Report\n**Tests pass** on both platforms." })), NOW),
		).toEqual({
			kind: "report",
			text: "Tests pass on both platforms.",
		});
		const finished = subagentWhy(rowOf(done("d", { reportPreview: undefined })), NOW);
		const stopped = subagentWhy(rowOf(done("s", { outcome: "stopped" })), NOW);
		expect([finished.kind, stopped.kind]).toEqual(["finished", "stopped"]);
		expect(finished.text).toMatch(/\S/);
		expect(stopped.text).toMatch(/\S/);
		expect(stopped.text).not.toBe(finished.text);
	});

	// What a subagent's transcript row and the tray count too: its own
	// subagents that are themselves running. A finished subagent is not
	// waited on, even while its own subagent or command still runs.
	it("waits only on its own subagents that are still running", () => {
		const finishedWithRunningChild = done("c", { child: session("local:c", [entry(running("g"))]) });
		const finishedWithLiveJob = done("j", { child: session("local:j", [{ kind: "shell", job: job(false) }]) });
		const parent = (...children: ActivityDelegate[]) =>
			running("p", { latestActivityAt: ago(10_000), child: session("local:p", children.map(entry)) });
		// Finished children leave it reading like a subagent with none.
		const alone = running("p", { latestActivityAt: ago(10_000) });
		expect(subagentWhy(rowOf(parent(finishedWithRunningChild, finishedWithLiveJob)), NOW)).toEqual(
			subagentWhy(rowOf(alone), NOW),
		);
		const waitingOnOne = subagentWhy(rowOf(parent(finishedWithRunningChild, running("r"))), NOW);
		expect(waitingOnOne.kind).toBe("waiting");
		expect(waitingOnOne.text).toContain("1");
	});

	it("says what a running subagent is doing with what the tree carries", () => {
		const commanding = running("r", {
			child: session("local:r", [{ kind: "shell", job: job(false, { command: "go test ./agent/..." }) }]),
		});
		expect(subagentWhy(rowOf(commanding), NOW)).toEqual({
			kind: "command",
			text: expect.stringContaining("go test ./agent/..."),
		});
		const waiting = running("w", {
			child: session("local:w", [entry(running("a")), entry(running("b")), entry(done("c"))]),
		});
		const onTwo = subagentWhy(rowOf(waiting), NOW);
		expect(onTwo).toEqual({ kind: "waiting", text: expect.stringContaining("2") });
		const waitingOnOne = running("o", { child: session("local:o", [entry(running("a")), entry(done("c"))]) });
		const onOne = subagentWhy(rowOf(waitingOnOne), NOW);
		expect(onOne).toEqual({ kind: "waiting", text: expect.stringContaining("1") });
		// One subagent reads in the singular.
		expect(onOne.text.replace("1", "#")).not.toBe(onTwo.text.replace("2", "#"));
		// A running row with nothing to say says nothing: the dot alone
		// speaks the fresh-versus-quiet distinction, whatever the clock reads.
		expect(subagentWhy(rowOf(running("q", { latestActivityAt: ago(4 * MIN) })), NOW)).toEqual({
			kind: "silent",
			text: "",
		});
	});

	it("shows a running subagent's stated intent as its why line", () => {
		expect(subagentWhy(rowOf(running("i", { latestIntent: "Reading the board." })), NOW)).toEqual({
			kind: "intent",
			text: "Reading the board.",
		});
		// The intent is the whole line: no quiet word rides beside it.
		expect(
			subagentWhy(rowOf(running("q", { latestActivityAt: ago(4 * MIN), latestIntent: "Reading the board." })), NOW),
		).toEqual({
			kind: "intent",
			text: "Reading the board.",
		});
	});

	it("keeps a terminal row's line over a stale intent", () => {
		expect(
			subagentWhy(rowOf(done("d", { reportPreview: "## Report\nAll tests pass.", latestIntent: "Stale line." })), NOW),
		).toEqual({ kind: "report", text: "All tests pass." });
		expect(
			subagentWhy(rowOf(failed("f", { reason: "go test exited 1 (3 times)", latestIntent: "Stale line." })), NOW),
		).toEqual({ kind: "failed", word: "Failed", text: "go test exited 1 (3 times)" });
	});

	// The silence the list times to dim a row's dot (useNowPastQuiet): every
	// running row carries its live silence - the dot dims behind an intent
	// or a command line too - while a frozen snapshot stays out, or the wake
	// would fire again and again for a silence that never grows.
	it("times the live silence of every running row, and never a frozen snapshot", () => {
		const commanding = running("r", {
			latestActivityAt: ago(10_000),
			child: session("local:r", [{ kind: "shell", job: job(false, { command: "go test ./agent/..." }) }]),
		});
		const waiting = running("w", { latestActivityAt: ago(10_000), child: session("local:w", [entry(running("a"))]) });
		// Only a snapshot of its silence, with no time it can grow from.
		const snapshotOnly = delegate("p", { quietForMs: 10_000 });
		expect(subagentQuietWake(rowOf(commanding), NOW)).toBe(10_000);
		expect(subagentQuietWake(rowOf(waiting), NOW)).toBe(10_000);
		expect(subagentQuietWake(rowOf(snapshotOnly), NOW)).toBeUndefined();
		for (const settled of [done("d"), failed("f")]) {
			expect(subagentQuietWake(rowOf(settled), NOW)).toBeUndefined();
		}
	});
});

describe("time in its state (ruling 7)", () => {
	it("is how long a running one has run, and how long since one failed or finished", () => {
		expect(timeInState(rowOf(running("r")), NOW)).toBe(4 * MIN);
		expect(timeInState(rowOf(failed("f")), NOW)).toBe(6 * MIN);
		expect(timeInState(rowOf(done("d", { runEndedAt: undefined })), NOW)).toBeNull();
	});
});

describe("the last line", () => {
	const coordinatorModel = "lunaroute/glm-5.3-vision";
	const name = (model: string) => (model === "deepseek-4.1-flash" ? "DeepSeek 4.1 Flash" : model);

	it("prints who started it, a model that differs from the coordinator's, its own branch and its tokens", () => {
		const rows = flattenSubagents(
			tree(
				failed("Fix race in tree settle", {
					model: "glm-5.3-vision",
					worktree: { path: "/w/fix", branch: "fix-settle-race", headSha: "abc", ahead: 2, dirty: false },
					usage: { inputTokens: 1_000_000, outputTokens: 200_000, totalTokens: 1_200_000 },
					child: session("local:settle", [
						entry(
							running("Check drain ordering in tests", {
								model: "deepseek-4.1-flash",
								usage: { inputTokens: 200_000, outputTokens: 10_000 },
							}),
						),
					]),
				}),
			),
		);
		expect(subagentLastLine(rows[0] as SubagentRow, coordinatorModel, name)).toEqual({
			branch: "fix-settle-race",
			tokens: "1.2M tokens",
		});
		expect(subagentLastLine(rows[1] as SubagentRow, coordinatorModel, name)).toEqual({
			parent: "Fix race in tree settle",
			model: "DeepSeek 4.1 Flash",
		});
	});

	// The hub fills a subagent's usage from its finished runs only, so while it
	// runs the count would be an earlier run's, or nothing. A running row shows
	// no tokens; a finished or failed one shows its run's.
	it("shows a finished or failed run's tokens, and none while a subagent runs", () => {
		const usage = { inputTokens: 200_000, outputTokens: 10_000, totalTokens: 210_000 };
		expect(subagentLastLine(rowOf(running("r", { usage })), coordinatorModel, name)).toBeNull();
		expect(subagentLastLine(rowOf(done("d", { usage })), coordinatorModel, name)).toEqual({ tokens: "210K tokens" });
		expect(subagentLastLine(rowOf(failed("f", { usage })), coordinatorModel, name)).toEqual({ tokens: "210K tokens" });
	});

	it("has no last line when nothing applies, and hides the model while the coordinator's is unknown", () => {
		expect(subagentLastLine(rowOf(running("r")), coordinatorModel, name)).toBeNull();
		expect(subagentLastLine(rowOf(running("r", { model: "deepseek-4.1-flash" })), null, name)).toBeNull();
	});

	it("knows one model under two spellings", () => {
		expect(sameModel("lunaroute/glm-5.3-vision", "glm-5.3-vision")).toBe(true);
		expect(sameModel("GLM-5.3-Vision", "glm-5.3-vision")).toBe(true);
		expect(sameModel("gpt-5.6", "glm-5.3-vision")).toBe(false);
	});
});

it("filters by title, ignoring case and surrounding space", () => {
	const row = rowOf(running("Check drain ordering in tests"));
	expect(matchesSearch(row, "  DRAIN ")).toBe(true);
	expect(matchesSearch(row, "settle")).toBe(false);
	expect(matchesSearch(row, "")).toBe(true);
});

// Shell jobs join the Activity list (Jesse's ruling on shell jobs): each is a
// row with its state, its description, and the session or subagent that
// started it, in the same flat list by state as the subagents.
describe("shell jobs in the Activity list", () => {
	const COORDINATOR = "Get PR 2138 Test Clean";
	const shell = (j: ActivityJob): ActivityEntry => ({ kind: "shell", job: j });
	const activityTree = (): ActivityTree => ({
		revision: 1,
		root: session("local:coord", [
			shell(
				job(false, {
					jobId: "j-root",
					ownerRef: "local:coord",
					ownerSessionId: "coord",
					description: "Serving the docs",
					command: "npm run docs",
				}),
			),
			entry(
				done("Fix race in tree settle", {
					child: session("local:fix", [
						shell(
							job(true, {
								jobId: "j-child",
								description: "",
								command: "go test ./agent/...\n# second line",
								status: "command_exited_nonzero",
								outcome: "failure",
								exitCode: 1,
								endedAt: ago(MIN),
							}),
						),
					]),
				}),
			),
		]),
	});

	it("lists every shell job with its state, its title and who started it", () => {
		const jobs = flattenJobs(activityTree(), COORDINATOR);
		const subagents = flattenSubagents(activityTree());
		expect(subagents.map((row) => row.title)).toEqual(["Fix race in tree settle"]);
		expect(jobs.map((row) => [row.id, row.state, row.title, row.owner])).toEqual([
			["j-root", "running", "Serving the docs", COORDINATOR],
			["j-child", "failed", "go test ./agent/...", "Fix race in tree settle"],
		]);
	});

	it("treats a whitespace-only job description as absent and names the row by its command", () => {
		const blank = job(false, { jobId: "j-blank", description: "   ", command: "make lint\n# second line" });
		const [row] = flattenJobs({ revision: 1, root: session("local:coord", [shell(blank)]) }, COORDINATOR);
		if (row === undefined) throw new Error("no job row");
		expect(row.title).toBe("make lint");
	});

	// One list in the tree's own walk order, jobs interleaved with the
	// subagents that ran them, so the screen needs no join (issue #3446).
	it("returns one list in walk order, jobs among the subagents", () => {
		expect(flattenActivity(activityTree(), COORDINATOR).map((row) => row.id)).toEqual([
			"j-root",
			"Fix race in tree settle",
			"j-child",
		]);
	});

	// A job id and a delegate id are different namespaces: one can't hide
	// the other (activityListKey keys them apart the same way).
	it("keeps a job and a subagent that share an id", () => {
		const tree: ActivityTree = {
			revision: 1,
			root: session("local:coord", [shell(job(false, { jobId: "same" })), entry(done("same"))]),
		};
		const jobs = flattenJobs(tree, COORDINATOR);
		const subagents = flattenSubagents(tree);
		expect(jobs.map((row) => row.id)).toEqual(["same"]);
		expect(subagents.map((row) => row.id)).toEqual(["same"]);
	});

	it("sorts jobs among subagents by state, and finds them by title, command or owner", () => {
		const all = flattenActivity(activityTree(), COORDINATOR);
		const sections = subagentSections(all);
		expect(sections.failed.map((row) => row.id)).toEqual(["j-child"]);
		expect(sections.running.map((row) => row.id)).toEqual(["j-root"]);
		expect(sections.done.map((row) => row.id)).toEqual(["Fix race in tree settle"]);
		expect(all.filter((row) => matchesSearch(row, "npm run")).map((row) => row.id)).toEqual(["j-root"]);
		expect(all.filter((row) => matchesSearch(row, "tree settle")).map((row) => row.id)).toEqual([
			"Fix race in tree settle",
			"j-child",
		]);
	});

	it("says a running job's status and quiet age, and a finished one's duration, in words", () => {
		const [running, finished] = flattenJobs(activityTree(), COORDINATOR);
		if (!running || !finished) throw new Error("no jobs");
		expect(shellJobMeta(running, NOW)).toBe("running · 2m");
		// A failed job names how it ended before its duration.
		const [ending, took, ...rest] = shellJobMeta(finished, NOW).split(" · ");
		expect(ending).toMatch(/\S/);
		expect(took).toBe("1m");
		expect(rest).toEqual([]);
	});

	// VoiceOver hears every ending, the clean one the meta leaves out included,
	// and its durations in words, as a subagent row's.
	it("reads a job to VoiceOver with how it ended, even a clean finish", () => {
		const [running, finished] = flattenJobs(activityTree(), COORDINATOR);
		if (!running || !finished) throw new Error("no jobs");
		expect(shellJobLabel(running, NOW)).toBe(
			"Shell job, Serving the docs, running, 2 minutes, under Get PR 2138 Test Clean",
		);
		expect(shellJobLabel(finished, NOW)).toBe(
			"Shell job, go test ./agent/..., Command failed, 1 minute, under Fix race in tree settle",
		);
		const clean = {
			...finished,
			state: "done" as const,
			job: { ...finished.job, status: "completed", outcome: "success" },
		};
		expect(shellJobLabel(clean, NOW)).toBe(
			"Shell job, go test ./agent/..., completed, 1 minute, under Fix race in tree settle",
		);
		const untimed = { ...clean, job: { ...clean.job, endedAt: undefined } };
		expect(shellJobMeta(untimed, NOW)).toBe("completed");
		expect(shellJobLabel(untimed, NOW)).toBe(
			"Shell job, go test ./agent/..., completed, under Fix race in tree settle",
		);
	});

	// The shared projection sets a job at the top of the tree when its
	// subagent's row isn't loaded yet (it's on a later page). Its owner can't be
	// named until that row loads, so it says so rather than naming the
	// coordinator.
	it("says a job's subagent isn't listed while that subagent's row isn't loaded", () => {
		const hoisted = job(false, { jobId: "j-later", ownerRef: "local:later", description: "Serving the docs" });
		const [row] = flattenJobs({ revision: 1, root: session("local:coord", [shell(hoisted)]) }, COORDINATOR);
		if (!row) throw new Error("no job");
		expect(row.owner).toBeUndefined();
		expect(shellJobOwner(row)).toBe("under a subagent that isn't listed");
		expect(shellJobLabel(row, NOW)).toBe(
			"Shell job, Serving the docs, running, 2 minutes, under a subagent that isn't listed",
		);
		expect(matchesSearch(row, "docs")).toBe(true);
		expect(matchesSearch(row, COORDINATOR)).toBe(false);
	});

	// The status words are the shared package's (jobStatusDisplay): the phone
	// once capitalized "stopped"/"cancelled" and said "Done"/"Failed", drifting
	// from the web's rows. One vocabulary now.
	it("words an ended job's status the way the web's rows do", () => {
		const stopped = job(true, { status: "stopped", reason: "runtime_lost", endedAt: ago(MIN) });
		const jobs = flattenJobs({ revision: 1, root: session("local:coord", [shell(stopped)]) }, COORDINATOR);
		const [row] = jobs;
		if (!row) throw new Error("no job");
		expect(row.state).toBe("done");
		expect(shellJobMeta(row, NOW)).toBe("stopped · 1m");
		expect(shellJobLabel(row, NOW)).toContain(", stopped, ");
	});

	// A completed status over a failure outcome is a failure (jobIsFailed), not a
	// clean finish: its status stays on the row instead of being left to the hue.
	it("leaves a job that ended badly, even under a completed status, un-clean", () => {
		const bad = job(true, { status: "completed", outcome: "failure", endedAt: ago(MIN) });
		const jobs = flattenJobs({ revision: 1, root: session("local:coord", [shell(bad)]) }, COORDINATOR);
		const [row] = jobs;
		if (!row) throw new Error("no job");
		expect(row.state).toBe("failed");
		expect(shellJobMeta(row, NOW)).toBe("completed · 1m");
	});
});

describe("qualified activity evidence", () => {
	it("keeps colliding logical IDs under distinct owners and resolves outcomes by transcript owner", () => {
		const left = done("same", {
			childRef: "local:child-a",
			ownerRef: "local:parent-a",
			reportPreview: "left",
			runGeneration: 1,
		});
		const right = done("same", {
			childRef: "local:child-b",
			ownerRef: "local:parent-b",
			reportPreview: "right",
			runGeneration: 1,
		});
		const t: ActivityTree = {
			revision: 1,
			root: session("local:coord", [
				entry(
					running("parent-a", {
						child: session("local:parent-a", [
							entry(left),
							{ kind: "shell", job: job(false, { jobId: "same", ownerRef: "local:parent-a" }) },
						]),
					}),
				),
				entry(
					running("parent-b", {
						child: session("local:parent-b", [
							entry(right),
							{ kind: "shell", job: job(false, { jobId: "same", ownerRef: "local:parent-b" }) },
						]),
					}),
				),
			]),
		};
		expect(flattenActivity(t, "Coordinator")).toHaveLength(6);
		expect(subagentOutcome(t, "same", NOW, "local:parent-a", 1)).toBe("left");
		expect(subagentOutcome(t, "same", NOW, "local:parent-b", 1)).toBe("right");
		expect(subagentOutcome(t, "same", NOW, "local:unrelated", 1)).toBeUndefined();
	});
	it("does not invent a total when only an input usage counter is present", () => {
		expect(subagentLastLine(rowOf(done("one", { usage: { inputTokens: 1200 } })), null, (x) => x)?.tokens).toBe(
			"1.2K input tokens",
		);
		expect(subagentLastLine(rowOf(done("none", { usage: {} })), null, (x) => x)?.tokens).toBeUndefined();
	});
});

// A coordinator parked in its finalization drain on open descendants reports
// that wait, not the intent it stated before the drain took the run. The hold
// outranks the intent exactly as it does on the web; the count only phrases it.
describe("a parked coordinator's drain wait", () => {
	const withDrainHold = (d: ActivityDelegate, count: number): ActivityDelegate =>
		({ ...d, drainHeldBySubagents: true, runningSubagentCount: count }) as ActivityDelegate;

	it("names the subagents it waits on instead of its frozen intent", () => {
		const parked = withDrainHold(running("c", { latestIntent: "Frozen pre-drain line." }), 2);
		const why = subagentWhy(rowOf(parked), NOW);
		expect(why.kind).toBe("waiting");
		expect(why.text).toContain("2");
		expect(why.text).not.toBe("Frozen pre-drain line.");

		const one = subagentWhy(rowOf(withDrainHold(running("c", { latestIntent: "Frozen pre-drain line." }), 1)), NOW);
		expect(one.kind).toBe("waiting");
		expect(one.text).toContain("1");
		// One subagent reads in the singular.
		expect(one.text.replace("1", "#")).not.toBe(why.text.replace("2", "#"));
	});

	// The hold has two kinds and the docs name both (#7331): a drain held open
	// on a managed background shell freezes the intent exactly as a held
	// subagent does, so the row names the job wait the way the web row does.
	const withJobHold = (d: ActivityDelegate, count: number): ActivityDelegate =>
		({ ...d, drainHeldByJobs: true, runningJobCount: count }) as ActivityDelegate;

	it("names the running job its drain holds open instead of its frozen intent", () => {
		const parked = withJobHold(running("c", { latestIntent: "Frozen pre-drain line." }), 1);
		expect(subagentWhy(rowOf(parked), NOW)).toEqual({ kind: "waiting", text: "Waiting on 1 running job" });
		// Two jobs read in the plural.
		const two = withJobHold(running("c", { latestIntent: "Frozen pre-drain line." }), 2);
		expect(subagentWhy(rowOf(two), NOW)).toEqual({ kind: "waiting", text: "Waiting on 2 running jobs" });
	});

	it("phrases a drain held by both subagents and jobs as the web row does", () => {
		const both = {
			...withJobHold(running("c", { latestIntent: "Frozen pre-drain line." }), 1),
			drainHeldBySubagents: true,
			runningSubagentCount: 1,
		} as ActivityDelegate;
		expect(subagentWhy(rowOf(both), NOW)).toEqual({
			kind: "waiting",
			text: "Waiting on 1 subagent, 1 running job",
		});
	});

	it("keeps the intent when nothing is held", () => {
		// A count without the hold is a delegate still working with children.
		const working = { ...running("w", { latestIntent: "Reading the board." }), runningSubagentCount: 2 };
		expect(subagentWhy(rowOf(working as ActivityDelegate), NOW)).toEqual({
			kind: "intent",
			text: "Reading the board.",
		});
		// A hold with nothing countable states no wait either.
		expect(subagentWhy(rowOf(withDrainHold(running("h", { latestIntent: "Reading." }), 0)), NOW)).toEqual({
			kind: "intent",
			text: "Reading.",
		});
		expect(subagentWhy(rowOf(withJobHold(running("h", { latestIntent: "Reading." }), 0)), NOW)).toEqual({
			kind: "intent",
			text: "Reading.",
		});
		// A job count without the job hold is a delegate still working with a
		// background shell, not a parked run.
		const shellWorking = { ...running("j", { latestIntent: "Reading." }), runningJobCount: 1 };
		expect(subagentWhy(rowOf(shellWorking as ActivityDelegate), NOW)).toEqual({
			kind: "intent",
			text: "Reading.",
		});
	});
});
